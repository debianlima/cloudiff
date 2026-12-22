package pgwire

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestParseDSN(t *testing.T) {
	config, err := ParseDSN("postgres://cloudiff:p%40ss@db.internal:6432/executor?sslmode=verify-full&sslrootcert=/etc/ssl/ca.pem&connect_timeout=4")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if config.Host != "db.internal" || config.Port != 6432 || config.User != "cloudiff" || config.Database != "executor" {
		t.Fatalf("config = %+v", config)
	}
	if config.Password != "p@ss" {
		t.Fatalf("password = %q", config.Password)
	}
	if config.SSLMode != "verify-full" || config.SSLRootCert != "/etc/ssl/ca.pem" {
		t.Fatalf("tls = %+v", config)
	}
	if config.Timeout.Seconds() != 4 {
		t.Fatalf("timeout = %s", config.Timeout)
	}
	// Defaults.
	plain, err := ParseDSN("postgres://user:secret@127.0.0.1/db")
	if err != nil {
		t.Fatalf("plain: %v", err)
	}
	if plain.Port != 5432 || plain.SSLMode != "disable" {
		t.Fatalf("defaults = %+v", plain)
	}
	for _, bad := range []string{
		"",
		"host=127.0.0.1 user=postgres",
		"postgres://user@host/db?sslmode=banana",
		"postgres://user@host:abc/db",
		"postgres:///db",
	} {
		if _, err := ParseDSN(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// TestPBKDF2SHA256 pins the implementation to the published SHA-256 vectors
// (RFC 7914 test vectors for PBKDF2-HMAC-SHA256).
func TestPBKDF2SHA256(t *testing.T) {
	cases := []struct{ password, salt, expected string }{
		{"password", "salt", "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{"password", "salt", "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"},
	}
	// Second case uses two iterations, the first one.
	iterations := []int{1, 2}
	for index, test := range cases {
		derived := hex.EncodeToString(pbkdf2SHA256([]byte(test.password), []byte(test.salt), iterations[index], 32))
		if derived != test.expected {
			t.Fatalf("pbkdf2(%d) = %s want %s", iterations[index], derived, test.expected)
		}
	}
}

func TestScramRejectsNonceMismatch(t *testing.T) {
	state, err := newScram(Config{User: "postgres", Password: "secret"})
	if err != nil {
		t.Fatalf("scram: %v", err)
	}
	first, err := state.clientFirst()
	if err != nil {
		t.Fatalf("client first: %v", err)
	}
	if !strings.HasPrefix(first, "n,,n=,r=") {
		t.Fatalf("client first = %q", first)
	}
	if _, err := state.clientFinal("r=othernonce,s=c2FsdA==,i=4096"); err == nil {
		t.Fatalf("accepted a foreign nonce")
	}
	if _, err := state.clientFinal("r=" + state.clientNonce + ",s=!!!,i=4096"); err == nil {
		t.Fatalf("accepted an invalid salt")
	}
	final, err := state.clientFinal("r=" + state.clientNonce + "server,s=c2FsdA==,i=4096")
	if err != nil {
		t.Fatalf("client final: %v", err)
	}
	if !strings.HasPrefix(final, "c=biws,r=") || !strings.Contains(final, ",p=") {
		t.Fatalf("client final = %q", final)
	}
	if err := state.verifyServer("v=" + hex.EncodeToString([]byte("wrong"))); err == nil {
		t.Fatalf("accepted a bad server signature")
	}
	if err := state.verifyServer("e=other-error"); err == nil {
		t.Fatalf("accepted a server error")
	}
}

func TestServerErrorFormatting(t *testing.T) {
	body := []byte("SERROR\x00C42P01\x00Mrelation \"x\" does not exist\x00Ddetail\x00\x00")
	error := serverError(body)
	if error.Error() != `postgres 42P01: relation "x" does not exist` {
		t.Fatalf("message = %q", error.Error())
	}
	if !IsUndefinedTable(error) {
		t.Fatalf("42P01 not recognised as undefined table")
	}
	if IsUndefinedTable(&ServerError{Code: "23505"}) {
		t.Fatalf("unique violation misread as undefined table")
	}
}

func TestDecodeDataRowRejectsTruncation(t *testing.T) {
	if _, err := decodeDataRow([]byte{0, 0}); err != nil {
		t.Fatalf("empty row: %v", err)
	}
	if _, err := decodeDataRow([]byte{0, 2, 0, 0, 0, 5, 'a'}); err == nil {
		t.Fatalf("accepted a truncated value")
	}
	row, err := decodeDataRow([]byte{0, 2, 0, 0, 0, 1, 'a', 255, 255, 255, 255})
	if err != nil {
		t.Fatalf("null row: %v", err)
	}
	if len(row) != 2 || row[0] != "a" || row[1] != "" {
		t.Fatalf("row = %v", row)
	}
}
