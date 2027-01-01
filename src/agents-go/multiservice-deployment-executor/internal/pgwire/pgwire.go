// Package pgwire is a deliberately small PostgreSQL client.
//
// The migration rule for this agent is "no external modules": the binary is a
// static ELF built with CGO_ENABLED=0 and no go.sum. That rules out lib/pq and
// pgx, so this package implements exactly the parts of the protocol the state
// adapter needs: startup, TLS upgrade, cleartext/MD5/SCRAM-SHA-256
// authentication, the extended query protocol with text parameters, and
// RowDescription/DataRow decoding. Anything else is rejected loudly instead of
// being half-implemented.
package pgwire

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the resolved connection target.
type Config struct {
	Host     string
	Port     int
	User     string
	Password string
	Database string
	// SSLMode is disable, require (verify nothing) or verify-full.
	SSLMode string
	// SSLRootCert is required by verify-full; empty uses the system pool.
	SSLRootCert string
	Timeout     time.Duration
}

// ParseDSN accepts postgres:// URLs. Keyword/value DSNs are rejected because a
// partially parsed DSN is worse than a clear error.
func ParseDSN(dsn string) (Config, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return Config{}, errors.New("empty postgres DSN")
	}
	if !strings.HasPrefix(trimmed, "postgres://") && !strings.HasPrefix(trimmed, "postgresql://") {
		return Config{}, fmt.Errorf("unsupported postgres DSN %q: use postgres:// URL form", firstN(trimmed, 16))
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return Config{}, fmt.Errorf("parse postgres DSN: %w", err)
	}
	query := parsed.Query()
	port := 5432
	if raw := parsed.Port(); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 65535 {
			return Config{}, fmt.Errorf("invalid postgres port %q", raw)
		}
		port = value
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	password, _ := parsed.User.Password()
	config := Config{
		Host: parsed.Hostname(), Port: port,
		User: parsed.User.Username(), Password: password, Database: database,
		SSLMode:     strings.ToLower(query.Get("sslmode")),
		SSLRootCert: query.Get("sslrootcert"),
		Timeout:     10 * time.Second,
	}
	if config.SSLMode == "" {
		config.SSLMode = "disable"
	}
	switch config.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return Config{}, fmt.Errorf("unsupported sslmode %q", config.SSLMode)
	}
	if raw := query.Get("connect_timeout"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 0 {
			return Config{}, fmt.Errorf("invalid connect_timeout %q", raw)
		}
		config.Timeout = time.Duration(seconds) * time.Second
	}
	if config.Host == "" {
		return Config{}, errors.New("postgres DSN has no host")
	}
	return config, nil
}

// Conn is one authenticated connection. It is not safe for concurrent use.
type Conn struct {
	config Config
	conn   net.Conn
	reader *messageReader
	// parameters mirrors ParameterStatus (server_version, ...).
	parameters map[string]string
	dead       bool
}

// Dial opens and authenticates a connection.
func Dial(ctx context.Context, config Config) (*Conn, error) {
	dialer := &net.Dialer{Timeout: config.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(config.Host, strconv.Itoa(config.Port)))
	if err != nil {
		return nil, fmt.Errorf("postgres dial: %w", err)
	}
	client := &Conn{config: config, conn: conn, reader: newMessageReader(conn), parameters: map[string]string{}}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(config.Timeout))
	}
	if err := client.upgradeTLS(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := client.startup(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return client, nil
}

// Parameters returns the server parameters observed during startup.
func (c *Conn) Parameters() map[string]string {
	out := map[string]string{}
	for key, value := range c.parameters {
		out[key] = value
	}
	return out
}

// Close releases the connection.
func (c *Conn) Close() error {
	if c == nil || c.dead {
		return nil
	}
	c.dead = true
	// Terminate.
	_ = c.writeMessage('X', nil)
	return c.conn.Close()
}

func (c *Conn) upgradeTLS() error {
	if c.config.SSLMode == "disable" || c.config.SSLMode == "allow" {
		return nil
	}
	request := make([]byte, 8)
	binary.BigEndian.PutUint32(request[0:4], 8)
	binary.BigEndian.PutUint32(request[4:8], 80877103)
	if _, err := c.conn.Write(request); err != nil {
		return fmt.Errorf("postgres SSLRequest: %w", err)
	}
	answer := make([]byte, 1)
	if _, err := io.ReadFull(c.conn, answer); err != nil {
		return fmt.Errorf("postgres SSLRequest reply: %w", err)
	}
	if answer[0] != 'S' {
		if c.config.SSLMode == "prefer" {
			return nil
		}
		return fmt.Errorf("postgres server refused TLS (sslmode=%s)", c.config.SSLMode)
	}
	tlsConfig := &tls.Config{
		ServerName: c.config.Host,
		MinVersion: tls.VersionTLS12,
	}
	switch c.config.SSLMode {
	case "require", "prefer":
		// Encrypted, certificate not inspected: same meaning as libpq.
		tlsConfig.InsecureSkipVerify = true
	case "verify-ca":
		tlsConfig.InsecureSkipVerify = true
		tlsConfig.VerifyPeerCertificate = verifyAgainstPool(c.config.SSLRootCert, false)
	case "verify-full":
		tlsConfig.InsecureSkipVerify = false
		tlsConfig.VerifyPeerCertificate = verifyAgainstPool(c.config.SSLRootCert, true)
	}
	upgraded := tls.Client(c.conn, tlsConfig)
	if err := upgraded.Handshake(); err != nil {
		return fmt.Errorf("postgres TLS handshake: %w", err)
	}
	c.conn = upgraded
	c.reader = newMessageReader(upgraded)
	return nil
}

func verifyAgainstPool(rootCert string, _ bool) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		roots := x509.NewCertPool()
		if rootCert != "" {
			pem, err := os.ReadFile(rootCert)
			if err != nil {
				return fmt.Errorf("read sslrootcert: %w", err)
			}
			if !roots.AppendCertsFromPEM(pem) {
				return errors.New("sslrootcert has no certificates")
			}
		} else {
			system, err := x509.SystemCertPool()
			if err != nil {
				return fmt.Errorf("system cert pool: %w", err)
			}
			roots = system
		}
		certs := make([]*x509.Certificate, 0, len(rawCerts))
		for _, raw := range rawCerts {
			certificate, err := x509.ParseCertificate(raw)
			if err != nil {
				return err
			}
			certs = append(certs, certificate)
		}
		if len(certs) == 0 {
			return errors.New("postgres presented no certificate")
		}
		intermediates := x509.NewCertPool()
		for _, certificate := range certs[1:] {
			intermediates.AddCert(certificate)
		}
		_, err := certs[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates})
		return err
	}
}

func (c *Conn) startup() error {
	payload := make([]byte, 0, 128)
	payload = appendInt32(payload, 196608) // protocol 3.0
	for key, value := range map[string]string{
		"user": c.config.User, "database": c.config.Database,
		"client_encoding": "UTF8", "application_name": "multiservice-deployment-executor",
	} {
		if value == "" && key != "user" {
			continue
		}
		payload = appendCString(payload, key)
		payload = appendCString(payload, value)
	}
	payload = append(payload, 0)
	message := make([]byte, 4)
	binary.BigEndian.PutUint32(message, uint32(len(payload)+4))
	if _, err := c.conn.Write(append(message, payload...)); err != nil {
		return fmt.Errorf("postgres startup: %w", err)
	}
	scram, err := newScram(c.config)
	if err != nil {
		return err
	}
	for {
		header, body, err := c.reader.next()
		if err != nil {
			return fmt.Errorf("postgres startup read: %w", err)
		}
		switch header {
		case 'R':
			if len(body) < 4 {
				return errors.New("postgres: truncated authentication request")
			}
			kind := binary.BigEndian.Uint32(body[0:4])
			switch kind {
			case 0: // AuthenticationOk
				continue
			case 3: // cleartext
				if err := c.sendPassword(c.config.Password); err != nil {
					return err
				}
			case 5: // md5
				if len(body) < 8 {
					return errors.New("postgres: truncated md5 salt")
				}
				if err := c.sendPassword(md5Password(c.config.User, c.config.Password, body[4:8])); err != nil {
					return err
				}
			case 10: // SASL
				mechanisms := strings.Split(strings.TrimRight(string(body[4:]), "\x00"), "\x00")
				supported := false
				for _, mechanism := range mechanisms {
					if mechanism == "SCRAM-SHA-256" {
						supported = true
					}
				}
				if !supported {
					return fmt.Errorf("postgres: unsupported SASL mechanisms %v", mechanisms)
				}
				initial, err := scram.clientFirst()
				if err != nil {
					return err
				}
				if err := c.sendSASLInitial("SCRAM-SHA-256", initial); err != nil {
					return err
				}
			case 11: // SASLContinue
				final, err := scram.clientFinal(string(body[4:]))
				if err != nil {
					return err
				}
				if err := c.sendSASLResponse(final); err != nil {
					return err
				}
			case 12: // SASLFinal
				if err := scram.verifyServer(string(body[4:])); err != nil {
					return err
				}
			default:
				return fmt.Errorf("postgres: unsupported authentication method %d", kind)
			}
		case 'S':
			parts := strings.SplitN(string(body), "\x00", 3)
			if len(parts) >= 2 {
				c.parameters[parts[0]] = parts[1]
			}
		case 'K':
			// Backend key data is only needed for CancelRequest.
		case 'E':
			return serverError(body)
		case 'Z':
			return nil
		case 'N':
			continue
		default:
			return fmt.Errorf("postgres: unexpected startup message %q", header)
		}
	}
}

func (c *Conn) sendPassword(password string) error {
	payload := appendCString(nil, password)
	return c.writeMessage('p', payload)
}

func (c *Conn) sendSASLInitial(mechanism, initial string) error {
	payload := appendCString(nil, mechanism)
	payload = appendInt32(payload, int32(len(initial)))
	payload = append(payload, initial...)
	return c.writeMessage('p', payload)
}

func (c *Conn) sendSASLResponse(response string) error {
	// SASLResponse is a raw byte string, not a NUL-terminated one: PostgreSQL
	// rejects a trailing NUL with "Message length does not match input length".
	return c.writeMessage('p', []byte(response))
}

// Query runs one statement with text parameters and returns all rows.
func (c *Conn) Query(ctx context.Context, sql string, args ...any) ([][]string, error) {
	if c.dead {
		return nil, errors.New("postgres: connection closed")
	}
	values := make([]string, 0, len(args))
	nulls := make([]bool, 0, len(args))
	for _, arg := range args {
		if arg == nil {
			values = append(values, "")
			nulls = append(nulls, true)
			continue
		}
		values = append(values, stringify(arg))
		nulls = append(nulls, false)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(deadline)
	} else {
		_ = c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	defer func() { _ = c.conn.SetDeadline(time.Time{}) }()

	// Parse (unnamed statement).
	parse := appendCString(nil, "")
	parse = appendCString(parse, sql)
	parse = appendInt16(parse, int16(len(values)))
	for range values {
		parse = appendInt32(parse, 0) // let the server infer the type
	}
	if err := c.writeMessage('P', parse); err != nil {
		return nil, err
	}
	// Bind with text format everywhere.
	bind := appendCString(nil, "")
	bind = appendCString(bind, "")
	bind = appendInt16(bind, 0) // no parameter formats (text)
	bind = appendInt16(bind, int16(len(values)))
	for index, value := range values {
		if nulls[index] {
			bind = appendInt32(bind, -1)
			continue
		}
		bind = appendInt32(bind, int32(len(value)))
		bind = append(bind, value...)
	}
	bind = appendInt16(bind, 0) // text results
	if err := c.writeMessage('B', bind); err != nil {
		return nil, err
	}
	execute := appendCString(nil, "")
	execute = appendInt32(execute, 0)
	if err := c.writeMessage('E', execute); err != nil {
		return nil, err
	}
	if err := c.writeMessage('S', nil); err != nil {
		return nil, err
	}

	rows := [][]string{}
	for {
		header, body, err := c.reader.next()
		if err != nil {
			return nil, err
		}
		switch header {
		case 'D':
			row, err := decodeDataRow(body)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		case 'T', '1', '2', 'C', '3', 'n':
			continue
		case 'E':
			return nil, serverError(body)
		case 'Z':
			return rows, nil
		case 'N':
			continue
		default:
			return nil, fmt.Errorf("postgres: unexpected query message %q", header)
		}
	}
}

// Exec runs one statement and discards its rows.
func (c *Conn) Exec(ctx context.Context, sql string, args ...any) error {
	_, err := c.Query(ctx, sql, args...)
	return err
}

func (c *Conn) Ping(ctx context.Context) error {
	rows, err := c.Query(ctx, "select 1")
	if err != nil {
		return err
	}
	if len(rows) == 0 || len(rows[0]) == 0 || rows[0][0] != "1" {
		return errors.New("postgres ping returned no row")
	}
	return nil
}

// ---------------------------------------------------------------- helpers ---

func decodeDataRow(body []byte) ([]string, error) {
	if len(body) < 2 {
		return nil, errors.New("postgres: truncated DataRow")
	}
	count := int(binary.BigEndian.Uint16(body[0:2]))
	out := make([]string, 0, count)
	offset := 2
	for index := 0; index < count; index++ {
		if offset+4 > len(body) {
			return nil, errors.New("postgres: truncated DataRow column")
		}
		length := int32(binary.BigEndian.Uint32(body[offset : offset+4]))
		offset += 4
		if length < 0 {
			out = append(out, "")
			continue
		}
		if offset+int(length) > len(body) {
			return nil, errors.New("postgres: truncated DataRow value")
		}
		out = append(out, string(body[offset:offset+int(length)]))
		offset += int(length)
	}
	return out, nil
}

func serverError(body []byte) error {
	fields := map[string]string{}
	offset := 0
	for offset < len(body) && body[offset] != 0 {
		code := string(body[offset])
		offset++
		end := offset
		for end < len(body) && body[end] != 0 {
			end++
		}
		fields[code] = string(body[offset:end])
		offset = end + 1
	}
	message := fields["M"]
	if message == "" {
		message = "postgres error"
	}
	if code := fields["C"]; code != "" {
		return &ServerError{Code: code, Message: message, Detail: fields["D"], Hint: fields["H"]}
	}
	return &ServerError{Message: message}
}

// ServerError carries the PostgreSQL error fields the adapter maps to actions.
type ServerError struct {
	Code    string
	Message string
	Detail  string
	Hint    string
}

func (e *ServerError) Error() string {
	if e.Code == "" {
		return "postgres: " + e.Message
	}
	return fmt.Sprintf("postgres %s: %s", e.Code, e.Message)
}

// IsUndefinedTable reports whether the server rejected a missing relation.
func IsUndefinedTable(err error) bool {
	var server *ServerError
	if errors.As(err, &server) {
		return server.Code == "42P01"
	}
	return false
}

func stringify(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case []byte:
		return string(typed)
	case time.Time:
		return typed.UTC().Format("2006-01-02 15:04:05")
	default:
		return fmt.Sprint(value)
	}
}

func firstN(value string, n int) string {
	if len(value) <= n {
		return value
	}
	return value[:n] + "..."
}

// ---------------------------------------------------------------- md5 auth ---

func md5Password(user, password string, salt []byte) string {
	inner := md5.Sum([]byte(password + user))
	outer := md5.Sum(append([]byte(hex.EncodeToString(inner[:])), salt...))
	return "md5" + hex.EncodeToString(outer[:])
}

// ------------------------------------------------------------ SCRAM-SHA-256 ---

type scramState struct {
	user         string
	password     string
	clientNonce  string
	serverFirst  string
	finalMessage string
	saltedPass   []byte
	authMessage  string
	serverKey    []byte
}

func newScram(config Config) (*scramState, error) {
	nonce := make([]byte, 24)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("scram nonce: %w", err)
	}
	return &scramState{
		user:        config.User,
		password:    config.Password,
		clientNonce: base64.RawStdEncoding.EncodeToString(nonce),
	}, nil
}

func (s *scramState) clientFirst() (string, error) {
	if s.password == "" {
		return "", errors.New("postgres: SCRAM requires a password")
	}
	return "n,,n=,r=" + s.clientNonce, nil
}

func (s *scramState) clientFinal(serverFirst string) (string, error) {
	s.serverFirst = serverFirst
	attributes := parseScramAttributes(serverFirst)
	nonce, salt, iterations := attributes["r"], attributes["s"], attributes["i"]
	if nonce == "" || salt == "" || iterations == "" {
		return "", fmt.Errorf("postgres: invalid SCRAM server-first message %q", serverFirst)
	}
	if !strings.HasPrefix(nonce, s.clientNonce) {
		return "", errors.New("postgres: SCRAM nonce mismatch")
	}
	saltBytes, err := base64.StdEncoding.DecodeString(salt)
	if err != nil {
		return "", fmt.Errorf("postgres: SCRAM salt: %w", err)
	}
	rounds, err := strconv.Atoi(iterations)
	if err != nil || rounds < 4096 {
		return "", fmt.Errorf("postgres: invalid SCRAM iteration count %q", iterations)
	}
	// SCRAM normalizes the password with SASLprep; PostgreSQL applies SASLprep
	// to the user name only, passwords are used as-is by libpq.
	s.saltedPass = pbkdf2SHA256([]byte(s.password), saltBytes, rounds, 32)
	clientKey := hmacSHA256(s.saltedPass, []byte("Client Key"))
	storedKey := sha256.Sum256(clientKey)
	withoutProof := "c=biws,r=" + nonce
	s.authMessage = "n=,r=" + s.clientNonce + "," + serverFirst + "," + withoutProof
	clientSignature := hmacSHA256(storedKey[:], []byte(s.authMessage))
	proof := make([]byte, len(clientKey))
	for index := range clientKey {
		proof[index] = clientKey[index] ^ clientSignature[index]
	}
	s.serverKey = hmacSHA256(s.saltedPass, []byte("Server Key"))
	s.finalMessage = withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof)
	return s.finalMessage, nil
}

func (s *scramState) verifyServer(serverFinal string) error {
	attributes := parseScramAttributes(serverFinal)
	if serverErr := attributes["e"]; serverErr != "" {
		return fmt.Errorf("postgres: SCRAM server error %q", serverErr)
	}
	serverSignature := attributes["v"]
	if serverSignature == "" {
		return errors.New("postgres: SCRAM server-final without verifier")
	}
	expected := hmacSHA256(s.serverKey, []byte(s.authMessage))
	if subtleCompare(expected, decodeBase64(serverSignature)) != 0 {
		return errors.New("postgres: SCRAM server signature mismatch")
	}
	return nil
}

func parseScramAttributes(message string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(message, ",") {
		if index := strings.Index(part, "="); index > 0 {
			out[part[:index]] = part[index+1:]
		}
	}
	return out
}

func decodeBase64(value string) []byte {
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil
	}
	return decoded
}

func subtleCompare(left, right []byte) int {
	if len(left) != len(right) {
		return 1
	}
	var diff byte
	for index := range left {
		diff |= left[index] ^ right[index]
	}
	if diff != 0 {
		return 1
	}
	return 0
}

func hmacSHA256(key, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

// pbkdf2SHA256 implements PBKDF2-HMAC-SHA256 (RFC 2898) for SCRAM.
func pbkdf2SHA256(password, salt []byte, iterations, keyLength int) []byte {
	blocks := (keyLength + sha256.Size - 1) / sha256.Size
	derived := make([]byte, 0, blocks*sha256.Size)
	for block := 1; block <= blocks; block++ {
		counter := []byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)}
		first := hmacSHA256(password, append(append([]byte(nil), salt...), counter...))
		accumulated := append([]byte(nil), first...)
		previous := first
		for round := 1; round < iterations; round++ {
			previous = hmacSHA256(password, previous)
			for index := range accumulated {
				accumulated[index] ^= previous[index]
			}
		}
		derived = append(derived, accumulated...)
	}
	return derived[:keyLength]
}

// ---------------------------------------------------------------- framing ---

func (c *Conn) writeMessage(kind byte, payload []byte) error {
	frame := make([]byte, 5+len(payload))
	frame[0] = kind
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)+4))
	copy(frame[5:], payload)
	if _, err := c.conn.Write(frame); err != nil {
		c.dead = true
		return fmt.Errorf("postgres write %q: %w", kind, err)
	}
	return nil
}

type messageReader struct {
	conn io.Reader
}

func newMessageReader(conn io.Reader) *messageReader { return &messageReader{conn: conn} }

func (r *messageReader) next() (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(r.conn, header); err != nil {
		return 0, nil, err
	}
	length := int(binary.BigEndian.Uint32(header[1:5]))
	if length < 4 {
		return 0, nil, fmt.Errorf("postgres: invalid message length %d", length)
	}
	body := make([]byte, length-4)
	if _, err := io.ReadFull(r.conn, body); err != nil {
		return 0, nil, err
	}
	return header[0], body, nil
}

func appendInt16(buffer []byte, value int16) []byte {
	return append(buffer, byte(value>>8), byte(value))
}

func appendInt32(buffer []byte, value int32) []byte {
	return append(buffer, byte(value>>24), byte(value>>16), byte(value>>8), byte(value))
}

func appendCString(buffer []byte, value string) []byte {
	buffer = append(buffer, value...)
	return append(buffer, 0)
}
