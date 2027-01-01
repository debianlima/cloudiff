package artifact

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// Options is the frozen, non-secret executor configuration.
type Options struct {
	Bind                string
	Port                int
	Token               string
	ClassicToken        string
	StaticPolicyBase    string
	Node24Builder       string
	Node24Runtime       string
	Sites               map[string]string
	SyftImage           string
	TrivyImage          string
	ScanEnvFile         string
	TrivyCache          string
	ArtifactRoot        string
	MultiserviceRoot    string
	StateRoot           string
	ToolchainCatalog    string
	SigningKey          string
	SigningPublicKey    string
	ForjaURL            string
	ForjaToken          string
	TagPrefix           string
	MaxServices         int
	MaxHooks            int
	MaxArchiveBytes     int64
	MaxUnpackedBytes    int64
	MaxFiles            int
	FetchAttempts       int
	MaxBodyBytes        int64
	MaxConcurrentBuilds int
	RequestTimeout      time.Duration
	ShutdownTimeout     time.Duration
}

// Dependencies are the replaceable effects of the executor.
type Dependencies struct {
	Runner  Runner
	Fetcher Fetcher
	Store   Store
	Signer  Signer
	Checker ScriptChecker
	Clock   func() time.Time
	Sleep   func(time.Duration)
	Logger  *slog.Logger
	Metrics *Metrics
}

// Engine is the artifact executor core. It is safe for concurrent use.
type Engine struct {
	opts    Options
	runner  Runner
	fetcher Fetcher
	store   Store
	signer  Signer
	checker ScriptChecker
	clock   func() time.Time
	sleep   func(time.Duration)
	logger  *slog.Logger
	metrics *Metrics
	locks   sync.Map
	sem     chan struct{}
}

// NewEngine builds an engine, filling safe production defaults for any
// dependency that is not supplied.
func NewEngine(opts Options, deps Dependencies) (*Engine, error) {
	if opts.Token == "" {
		// The Python original also starts without a token and rejects every
		// authenticated route; keep that behaviour but make it visible.
		deps.Logger = loggerOr(deps.Logger)
		deps.Logger.Warn("CLOUDIF_ARTIFACT_EXECUTOR_TOKEN is empty: every authenticated route will answer 401")
	}
	if opts.SyftImage == "" || opts.TrivyImage == "" {
		return nil, fmt.Errorf("SYFT_IMAGE and TRIVY_IMAGE are required")
	}
	if !pinnedImageRe.MatchString(opts.SyftImage) || !pinnedImageRe.MatchString(opts.TrivyImage) {
		return nil, fmt.Errorf("SYFT_IMAGE and TRIVY_IMAGE must be pinned by @sha256:<64 hex>")
	}
	if opts.Sites == nil {
		return nil, fmt.Errorf("artifact sites are required")
	}
	if opts.MaxServices <= 0 {
		opts.MaxServices = 16
	}
	if opts.MaxHooks <= 0 {
		opts.MaxHooks = 32
	}
	if opts.MaxArchiveBytes <= 0 {
		opts.MaxArchiveBytes = 64 * 1024 * 1024
	}
	if opts.MaxUnpackedBytes <= 0 {
		opts.MaxUnpackedBytes = 256 * 1024 * 1024
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = 25000
	}
	if opts.TagPrefix == "" {
		opts.TagPrefix = "cloudif-static"
	}
	if opts.StaticPolicyBase == "" {
		opts.StaticPolicyBase = StaticPolicyBase
	}
	if opts.Node24Builder == "" {
		opts.Node24Builder = "node@sha256:a0b9bf06e4e6193cf7a0f58816cc935ff8c2a908f81e6f1a95432d679c54fbfd"
	}
	if opts.Node24Runtime == "" {
		opts.Node24Runtime = "gcr.io/distroless/nodejs24-debian12@sha256:6afed2f0373317ea4c66843fc7f1d4b4c88ef3e97254b2c5925793c2beb72809"
	}
	if opts.ArtifactRoot == "" {
		opts.ArtifactRoot = "/srv/cloudif/artifacts"
	}
	if opts.MultiserviceRoot == "" {
		opts.MultiserviceRoot = "/srv/cloudif/artifacts/multiservice"
	}
	if opts.StateRoot == "" {
		opts.StateRoot = "/var/lib/cloudif/artifact-executor"
	}
	if opts.TrivyCache == "" {
		opts.TrivyCache = "/srv/cloudif/scanners/trivy-cache"
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 30 * time.Minute
	}
	engine := &Engine{
		opts:    opts,
		runner:  deps.Runner,
		fetcher: deps.Fetcher,
		store:   deps.Store,
		signer:  deps.Signer,
		checker: deps.Checker,
		clock:   deps.Clock,
		sleep:   deps.Sleep,
		logger:  loggerOr(deps.Logger),
		metrics: deps.Metrics,
	}
	if engine.runner == nil {
		engine.runner = ExecRunner{}
	}
	if engine.store == nil {
		engine.store = NewFileStore(opts.StateRoot)
	}
	if engine.fetcher == nil {
		engine.fetcher = &HTTPFetcher{
			BaseURL: opts.ForjaURL, Token: opts.ForjaToken,
			MaxBytes: opts.MaxArchiveBytes, Attempts: opts.FetchAttempts,
		}
	}
	if engine.signer == nil {
		engine.signer = &Ed25519Signer{PrivateKeyPath: opts.SigningKey, PublicKeyPath: opts.SigningPublicKey}
	}
	if engine.checker == nil {
		engine.checker = BashChecker{}
	}
	if engine.clock == nil {
		engine.clock = time.Now
	}
	if engine.sleep == nil {
		engine.sleep = time.Sleep
	}
	if engine.metrics == nil {
		engine.metrics = NewMetrics()
	}
	if opts.MaxConcurrentBuilds > 0 {
		engine.sem = make(chan struct{}, opts.MaxConcurrentBuilds)
	}
	return engine, nil
}

func loggerOr(logger *slog.Logger) *slog.Logger {
	if logger != nil {
		return logger
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// Options returns the resolved configuration (read-only copy).
func (e *Engine) Options() Options { return e.opts }

// Metrics exposes the counters for the HTTP layer.
func (e *Engine) Metrics() *Metrics { return e.metrics }

func (e *Engine) now() time.Time { return e.clock() }

func (e *Engine) catalog() (map[string]any, error) { return loadCatalog(e.opts.ToolchainCatalog) }

// lockBuild serializes work for one build/job id so retries cannot interleave.
func (e *Engine) lockBuild(id string) func() {
	value, _ := e.locks.LoadOrStore(id, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

// acquire enforces the optional concurrency ceiling (429 on saturation).
func (e *Engine) acquire(ctx context.Context) (func(), error) {
	if e.sem == nil {
		return func() {}, nil
	}
	select {
	case e.sem <- struct{}{}:
		return func() { <-e.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, artifactError("artifact_busy", "O executor já está no limite de builds concorrentes.", "", 429, nil)
	}
}

// Signer signs and verifies provenance documents.
type Signer interface {
	Sign(payload []byte) ([]byte, error)
	Verify(payload, signature []byte) error
}

// Ed25519Signer signs provenance documents and verifies them before returning.
type Ed25519Signer struct {
	PrivateKeyPath string
	PublicKeyPath  string
}

func (s *Ed25519Signer) privateKey() (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(s.PrivateKeyPath)
	if err != nil {
		return nil, artifactError("signing_key_missing", "A chave de assinatura do executor não está configurada.", "", 503, nil)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("signing_key_invalid")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if edKey, ok := key.(ed25519.PrivateKey); ok {
			return edKey, nil
		}
		return nil, fmt.Errorf("signing_key_invalid")
	}
	if len(block.Bytes) == ed25519.SeedSize {
		return ed25519.NewKeyFromSeed(block.Bytes), nil
	}
	if len(block.Bytes) == ed25519.PrivateKeySize {
		return ed25519.PrivateKey(block.Bytes), nil
	}
	return nil, fmt.Errorf("signing_key_invalid")
}

func (s *Ed25519Signer) publicKey() (ed25519.PublicKey, error) {
	raw, err := os.ReadFile(s.PublicKeyPath)
	if err != nil {
		return nil, artifactError("signing_key_missing", "A chave de assinatura do executor não está configurada.", "", 503, nil)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("signing_public_key_invalid")
	}
	if key, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if edKey, ok := key.(ed25519.PublicKey); ok {
			return edKey, nil
		}
	}
	if len(block.Bytes) == ed25519.PublicKeySize {
		return ed25519.PublicKey(block.Bytes), nil
	}
	return nil, fmt.Errorf("signing_public_key_invalid")
}

// Sign returns the raw Ed25519 signature.
func (s *Ed25519Signer) Sign(payload []byte) ([]byte, error) {
	key, err := s.privateKey()
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(key, payload), nil
}

// Verify checks a signature against the configured public key.
func (s *Ed25519Signer) Verify(payload, signature []byte) error {
	key, err := s.publicKey()
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, payload, signature) {
		return fmt.Errorf("signature_verify_failed")
	}
	return nil
}
