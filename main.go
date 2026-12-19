// llm-router is a single front door for OpenAI-compatible LLM backends.
//
// Clients only ever name a tier — "amazing", "great", "fast" — and the router
// decides which backend serves it and what that backend calls the model. The
// tier name is the stable interface; the backend behind it is an
// implementation detail that can move between LM Studio, Splash, rapid-mlx or
// another machine without any client knowing.
//
// Re-pointing a tier is an edit to the config file. It takes effect on the
// next request with no restart, and because the file is the only state, the
// change survives a restart by construction — there is no database to drift
// from the file and no second place to look.
//
// Standard library only, deliberately. A host that fronts local models usually
// also holds model-server tokens, agent credentials and SSH keys, so a
// dependency tree is a liability there rather than a convenience.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// A Tier is one client-facing name and the backend that serves it.
type Tier struct {
	// Where the backend's OpenAI-compatible API lives, including the
	// version prefix, e.g. http://127.0.0.1:12345/v1
	BaseURL string `json:"base_url"`
	// What the BACKEND calls this model. The whole point of the router: a
	// client asks for "fast" and the backend may want "incoai/Qwen3.8-27B-Splash".
	Model string `json:"model"`
	// Credential for the backend. Prefer api_key_env so the token is not a
	// second copy sitting in this file.
	APIKey    string `json:"api_key,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// What the tier serves: "chat" (the default) for JSON endpoints such as
	// /v1/chat/completions, or "transcription" for POST /v1/audio/transcriptions.
	// Declared rather than guessed from the path so that a chat tier can never
	// be handed an audio upload, nor an audio tier a prompt.
	Kind string `json:"kind,omitempty"`
	// Overrides audit.log_bodies for requests routed to this tier, and also
	// keeps its responses out of the log when false. Omitted: follow the
	// audit setting. A transcription prompt carries the previous piece's
	// transcript, so a tier may need bodies paused while the rest stay on.
	LogBodies *bool `json:"log_bodies,omitempty"`
	// The context window, in tokens, that the backend serves for this tier.
	// Chat tiers only. The router does not enforce it: it is advertised on
	// GET /api/v1/models, where LM Studio-style clients read it to budget
	// their prompts and to decide whether the model needs loading first.
	// Omitted: not advertised.
	ContextLength int `json:"context_length,omitempty"`
}

const (
	kindChat          = "chat"
	kindTranscription = "transcription"

	// The one audio endpoint a transcription tier serves.
	transcriptionPath = "/v1/audio/transcriptions"
)

// kind is the effective kind: an omitted one means chat.
func (t Tier) kind() string {
	if t.Kind == "" {
		return kindChat
	}
	return t.Kind
}

func (t Tier) transcription() bool { return t.kind() == kindTranscription }

// key resolves the backend credential, environment first.
func (t Tier) key() string {
	if t.APIKeyEnv != "" {
		return os.Getenv(t.APIKeyEnv)
	}
	return t.APIKey
}

type Config struct {
	// Address to serve on. Must be 0.0.0.0 to be reachable from Docker via
	// host.docker.internal, which is how Open WebUI gets here.
	Listen string          `json:"listen"`
	Tiers  map[string]Tier `json:"tiers"`

	// Front-door credentials. A key is required by default: set at least one
	// of client_api_key, client_api_key_env, client_api_keys, client_key_file
	// or client_key_verifier. A config with none of them is refused unless it
	// says allow_unauthenticated.
	//
	// The static setting is a list because the fleet legitimately holds
	// several: LM Studio issues keys as sk-lm-<id>:<secret>, and this stack
	// has a different one per client. Keeping them distinct is worth it — a
	// machine can be revoked by deleting its entry here, without reissuing to
	// everyone else.
	ClientAPIKey    string   `json:"client_api_key,omitempty"`
	ClientAPIKeyEnv string   `json:"client_api_key_env,omitempty"`
	ClientAPIKeys   []string `json:"client_api_keys,omitempty"`

	// A local file of key hashes, never of keys, written by `llm-router keys`.
	// An absolute path. It is checked after the static keys, and it reloads
	// with the config. A file holding no keys accepts none.
	ClientKeyFile string `json:"client_key_file,omitempty"`

	// Accept every request without a key, for a fully trusted environment.
	// Refused alongside any credential setting, so that a leftover flag can
	// never silently disable keys.
	AllowUnauthenticated bool `json:"allow_unauthenticated,omitempty"`

	// Optional: let a backend decide whether a key is genuine when neither the
	// static keys nor the key file accept it. The router makes one GET against
	// the verifier with the presented bearer, and a 200 means the key is real.
	// Useful where another service issues the keys and new ones should work
	// here without a copy. LM Studio's keys can also be copied instead: it
	// stores them as unsalted SHA-512 hashes of the secret part, which
	// `llm-router keys import-lmstudio` carries into the key file. Either way
	// the check runs before any tier is chosen, so the key requirement covers
	// every backend — including Splash, which has no auth of its own.
	Verifier *Verifier `json:"client_key_verifier,omitempty"`

	// Request auditing. This router is the single point every LLM call on the
	// host passes through, which makes it the only place a complete record
	// can be kept.
	Audit *Audit `json:"audit,omitempty"`

	// Who a credential belongs to, keyed by key ID (the non-secret part of
	// sk-lm-<id>:<secret>). Purely for making the audit log readable: a line
	// saying "alice" beats one saying "sk-lm-AbCdEfGh". An entry here wins
	// over the key file's label for the same ID; a key with neither appears
	// by ID alone.
	ClientLabels map[string]string `json:"client_labels,omitempty"`

	// Refuse a reply whose model is neither the tier nor the tier's backend
	// model. Defaults ON. A backend that answers as something else is serving
	// the wrong model, which is worse than an error. Set false to disable
	// without a rebuild — the config hot-reloads.
	VerifyResponseModel *bool `json:"verify_response_model,omitempty"`

	// Fail fast when nothing is listening, rather than leaving a caller to
	// discover it after its own timeout. An agent pointed at a dead backend
	// stalling for an hour is the failure this exists to prevent.
	DialTimeoutMS int `json:"dial_timeout_ms,omitempty"`
	// How long to wait for the first response byte. Generous by default:
	// prefill on a long prompt against a large model legitimately takes
	// minutes before anything comes back.
	ResponseHeaderTimeoutMS int `json:"response_header_timeout_ms,omitempty"`

	// Cap on a multipart request body, i.e. an audio upload. Applies to
	// multipart only: JSON bodies stay uncapped, because a long-context or
	// vision request is legitimately enormous. The default is a little over
	// OpenAI's own 25 MB limit for transcription uploads.
	MaxUploadBytes int `json:"max_upload_bytes,omitempty"`

	// What ClientKeyFile held, read by loadConfig, so that one swap of the
	// live config replaces routing and keys together.
	keys *keyStore
}

// An Audit configures the request log. One JSON object per line, one file per
// day, pruned on a rolling window.
//
// JSON Lines rather than plain text on purpose: a prompt contains newlines and
// quotes, and an audit record that a prompt can break the format of is not an
// audit record. Every line stays greppable and `jq`-able.
type Audit struct {
	// Directory for audit-YYYY-MM-DD.jsonl. Created 0700; files 0600 —
	// with bodies on, this holds everything everyone typed.
	Dir string `json:"dir"`
	// Days to keep. Older files are deleted when the day rolls over.
	RetainDays int `json:"retain_days,omitempty"`
	// Record the request body, i.e. the prompt. On by default: it is the
	// part that shows what someone actually asked for.
	LogBodies *bool `json:"log_bodies,omitempty"`
	// Cap per record so one enormous context cannot dominate a day's file.
	MaxBodyBytes int `json:"max_body_bytes,omitempty"`
	// Record response bodies too. Off by default: for a stream this means
	// buffering the whole completion, and the prompt is what matters for
	// audit. Turn it on only if you need both halves of the conversation.
	LogResponses bool `json:"log_responses,omitempty"`
}

func (a *Audit) retain() int {
	if a.RetainDays > 0 {
		return a.RetainDays
	}
	return 7
}

func (a *Audit) bodies() bool {
	return a.LogBodies == nil || *a.LogBodies
}

// tierBodies is whether request bodies are logged for a request routed to t:
// the tier's own setting if it has one, else the audit-wide one.
func tierBodies(t Tier, a *Audit) bool {
	if t.LogBodies != nil {
		return *t.LogBodies
	}
	return a != nil && a.bodies()
}

func (a *Audit) maxBody() int {
	if a.MaxBodyBytes > 0 {
		return a.MaxBodyBytes
	}
	return 64 * 1024
}

// auditLog writes the records and owns rotation.
type auditLog struct {
	mu   sync.Mutex
	dir  string
	keep int
	day  string
	file *os.File
}

var audit *auditLog

func newAuditLog(a *Audit) (*auditLog, error) {
	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return nil, err
	}
	return &auditLog{dir: a.Dir, keep: a.retain()}, nil
}

// rollover opens today's file, closing yesterday's and pruning anything past
// the window. Caller holds the lock.
func (l *auditLog) rollover(now time.Time) error {
	day := now.Format("2006-01-02")
	if l.file != nil && l.day == day {
		return nil
	}
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
	path := filepath.Join(l.dir, "audit-"+day+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	l.file, l.day = f, day
	l.prune(now)
	return nil
}

// prune deletes audit files older than the retention window. Driven by the
// date in the filename, so a clock change cannot strand a file forever.
func (l *auditLog) prune(now time.Time) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	cutoff := now.AddDate(0, 0, -l.keep)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "audit-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		stamp := strings.TrimSuffix(strings.TrimPrefix(name, "audit-"), ".jsonl")
		when, err := time.ParseInLocation("2006-01-02", stamp, now.Location())
		if err != nil {
			continue
		}
		if when.Before(cutoff) {
			if err := os.Remove(filepath.Join(l.dir, name)); err == nil {
				log.Printf("audit: pruned %s (older than %d days)", name, l.keep)
			}
		}
	}
}

func (l *auditLog) write(rec map[string]any) {
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.rollover(time.Now()); err != nil {
		log.Printf("audit: cannot open log: %v", err)
		return
	}
	l.file.Write(append(line, '\n'))
}

// keyID is the identifying, NON-SECRET part of a credential. LM Studio issues
// sk-lm-<id>:<secret>, so everything before the colon names the key without
// revealing it — and it matches what the GUI shows. Anything else is reduced
// to a short hash. The secret is never written anywhere.
func keyID(key string) string {
	if key == "" {
		return ""
	}
	if i := strings.Index(key, ":"); i > 0 {
		return key[:i]
	}
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])[:12]
}

// record starts an audit record for a request. Returns nil when auditing is
// off, and every caller tolerates that.
func record(c *Config, r *http.Request) map[string]any {
	if audit == nil {
		return nil
	}
	id := keyID(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	rec := map[string]any{
		"ts":     time.Now().Format(time.RFC3339),
		"method": r.Method,
		"path":   r.URL.Path,
		// The direct peer. Behind a tunnel this is loopback for everyone,
		// which is exactly why forwarded_for is recorded beside it.
		"remote": r.RemoteAddr,
		"key":    id,
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		rec["forwarded_for"] = xff
	}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		rec["user_agent"] = ua
	}
	if label, ok := c.ClientLabels[id]; ok {
		rec["label"] = label
	} else if c.keys != nil && c.keys.labels[id] != "" {
		rec["label"] = c.keys.labels[id]
	}
	return rec
}

// finish stamps the outcome and writes the record.
func finish(rec map[string]any, start time.Time, status int, outcome string) {
	if rec == nil {
		return
	}
	rec["status"] = status
	rec["outcome"] = outcome
	rec["ms"] = time.Since(start).Milliseconds()
	audit.write(rec)
}

// A Verifier is a backend trusted to say whether a key is genuine.
type Verifier struct {
	// An OpenAI-compatible base URL whose GET /models requires a key, e.g.
	// LM Studio's. Must be loopback or otherwise trusted: whatever answers
	// here decides who may use this router.
	BaseURL string `json:"base_url"`
	// How long an accepted key is trusted without re-asking. A key revoked
	// in the GUI keeps working until its entry expires, so keep this short
	// enough that revocation is not a surprise.
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// How long a rejection is remembered. This is what stops a brute force
	// from the internet turning into one upstream request per guess.
	NegativeTTLSeconds int `json:"negative_ttl_seconds,omitempty"`
}

func (v *Verifier) ttl() time.Duration {
	if v.TTLSeconds > 0 {
		return time.Duration(v.TTLSeconds) * time.Second
	}
	return 5 * time.Minute
}

func (v *Verifier) negativeTTL() time.Duration {
	if v.NegativeTTLSeconds > 0 {
		return time.Duration(v.NegativeTTLSeconds) * time.Second
	}
	return 30 * time.Second
}

type verdict struct {
	ok      bool
	expires time.Time
}

// verified caches what the verifier said, keyed by a hash of the presented
// key so no plaintext credential is held in the map. Bounded, and cleared
// wholesale when it grows: an unauthenticated endpoint on the internet must
// not be able to grow the router's memory one guess at a time.
var (
	verified   = map[string]verdict{}
	verifiedMu sync.Mutex
)

const verifiedCap = 1024

func askVerifier(v *Verifier, key string) bool {
	sum := sha256.Sum256([]byte(key))
	id := string(sum[:])

	verifiedMu.Lock()
	if e, ok := verified[id]; ok && time.Now().Before(e.expires) {
		verifiedMu.Unlock()
		return e.ok
	}
	verifiedMu.Unlock()

	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(v.BaseURL, "/")+"/models", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := httpClient.Do(req)
	if err != nil {
		// The verifier being unreachable must not lock the fleet out: the
		// static keys and the key file, asked before it, still work. Answer
		// "not verified" rather than caching a rejection we cannot stand
		// behind.
		log.Printf("key verifier %s unreachable: %v", v.BaseURL, err)
		return false
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	ok := resp.StatusCode == http.StatusOK

	ttl := v.ttl()
	if !ok {
		ttl = v.negativeTTL()
	}
	verifiedMu.Lock()
	if len(verified) >= verifiedCap {
		verified = map[string]verdict{}
	}
	verified[id] = verdict{ok: ok, expires: time.Now().Add(ttl)}
	verifiedMu.Unlock()
	return ok
}

// clientKeys is every static credential the config names. Empty means only
// that the static list accepts nothing: a key file or a verifier still may,
// and with neither every request is refused. Only allow_unauthenticated opens
// the router.
func (c *Config) clientKeys() []string {
	keys := make([]string, 0, len(c.ClientAPIKeys)+2)
	if c.ClientAPIKey != "" {
		keys = append(keys, c.ClientAPIKey)
	}
	if c.ClientAPIKeyEnv != "" {
		if v := os.Getenv(c.ClientAPIKeyEnv); v != "" {
			keys = append(keys, v)
		}
	}
	for _, k := range c.ClientAPIKeys {
		if k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// A KeySource says whether a presented bearer is genuine. ok=false means
// "not mine", not "forbidden": the next source is asked.
type KeySource interface {
	Name() string // "static", "key_file", "verifier"
	Check(bearer string) (ok bool)
}

// keySources is every way this config can accept a key, in the order they are
// asked. An empty list accepts nothing.
func (c *Config) keySources() []KeySource {
	var sources []KeySource
	if static := c.clientKeys(); len(static) > 0 {
		sources = append(sources, staticKeys(static))
	}
	if c.keys != nil {
		sources = append(sources, c.keys)
	}
	if c.Verifier != nil {
		sources = append(sources, c.Verifier)
	}
	return sources
}

// staticKeys are the plaintext keys named in the config.
type staticKeys []string

func (staticKeys) Name() string { return "static" }

func (s staticKeys) Check(bearer string) bool {
	ok := false
	for _, want := range s {
		// Constant time, and every candidate is checked: this endpoint is
		// published to the internet, so the comparison should not leak the
		// key through timing or through which candidate matched.
		if subtle.ConstantTimeCompare([]byte(bearer), []byte(want)) == 1 {
			ok = true
		}
	}
	return ok
}

// Name and Check make a Verifier a KeySource.
func (v *Verifier) Name() string { return "verifier" }

// Check asks the backend that owns the keys. An empty bearer never justifies a
// round trip.
func (v *Verifier) Check(bearer string) bool {
	return bearer != "" && askVerifier(v, bearer)
}

// A keyStore is a loaded key file.
type keyStore struct {
	// SHA-512 of each key's secret part (the text after the first ':'), by
	// key ID. This is LM Studio's scheme. An unsalted fast hash is enough only
	// because the secrets are long and random.
	digests map[string][sha512.Size]byte
	labels  map[string]string
	stamp   string // the file's fileStamp when it was read
}

func (*keyStore) Name() string { return "key_file" }

func (k *keyStore) Check(bearer string) bool {
	id, secret, found := strings.Cut(bearer, ":")
	if !found || id == "" || secret == "" {
		return false
	}
	got := sha512.Sum512([]byte(secret))
	// An unknown ID is compared too, against the all-zero digest want then
	// holds, so that it costs the same as a known one.
	want, known := k.digests[id]
	match := subtle.ConstantTimeCompare(got[:], want[:]) == 1
	return match && known
}

// keyFileVersion is the only key file format there is so far.
const keyFileVersion = 1

type keyFile struct {
	Version int        `json:"version"`
	Keys    []keyEntry `json:"keys"`
}

type keyEntry struct {
	ID      string `json:"id"`
	SHA512  string `json:"sha512"` // base64 of the SHA-512 of the secret part
	Label   string `json:"label,omitempty"`
	Created string `json:"created,omitempty"` // RFC 3339
	Source  string `json:"source,omitempty"`  // lmstudio-import, generated, stdin
}

// keyIDPattern bars ':', which is where a key's ID ends.
var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// decodeDigest reads a stored hash. The error never quotes it.
func decodeDigest(s string) (d [sha512.Size]byte, err error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != sha512.Size {
		return d, fmt.Errorf("sha512 is not base64 of %d bytes", sha512.Size)
	}
	copy(d[:], raw)
	return d, nil
}

// scrubJSON keeps the contents of a credential file out of a decoding error:
// the standard messages can quote the input, so none is passed on as it is.
func scrubJSON(err error) error {
	var syntax *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax):
		return fmt.Errorf("not valid JSON near byte %d", syntax.Offset)
	case errors.As(err, &mistyped):
		return fmt.Errorf("wrong type for field %q", mistyped.Field)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("not valid JSON: it ends early")
	}
	// What is left is the unknown-field error, which quotes the name, and a
	// key pasted into the wrong place can be one.
	return errors.New("it has an unknown field")
}

// parseKeyFile is the one reading of a key file: the server loads with it, and
// the CLI checks with it what it is about to write. Errors never quote a hash,
// nor an ID that fails the rule, which may be a pasted key.
func parseKeyFile(raw []byte) (*keyFile, *keyStore, error) {
	var f keyFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err == io.EOF {
		return nil, nil, errors.New("the file is empty")
	} else if err != nil {
		return nil, nil, scrubJSON(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, errors.New("unexpected data after the JSON document")
	}
	if f.Version != keyFileVersion {
		return nil, nil, fmt.Errorf("unsupported version %d (want %d)", f.Version, keyFileVersion)
	}
	store := &keyStore{digests: map[string][sha512.Size]byte{}, labels: map[string]string{}}
	for i, e := range f.Keys {
		if !keyIDPattern.MatchString(e.ID) {
			return nil, nil, fmt.Errorf("key %d: id must match %s", i+1, keyIDPattern)
		}
		if _, dup := store.digests[e.ID]; dup {
			return nil, nil, fmt.Errorf("key %d: duplicate id %q", i+1, e.ID)
		}
		digest, err := decodeDigest(e.SHA512)
		if err != nil {
			return nil, nil, fmt.Errorf("key %q: %w", e.ID, err)
		}
		if e.Created != "" {
			if _, err := time.Parse(time.RFC3339, e.Created); err != nil {
				return nil, nil, fmt.Errorf("key %q: created is not an RFC 3339 time", e.ID)
			}
		}
		store.digests[e.ID] = digest
		if e.Label != "" {
			store.labels[e.ID] = e.Label
		}
	}
	return &f, store, nil
}

// loadKeyStore reads the key file the config names. One that others can read
// is reported and still used: refusing it at startup would crash-loop every
// tier under KeepAlive.
func loadKeyStore(path string) (*keyStore, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Stat before reading, so that a later write can only look newer.
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	_, store, err := parseKeyFile(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	store.stamp = stampOf(fi)
	if mode := fi.Mode().Perm(); mode&0o077 != 0 {
		log.Printf("WARNING: key file %s is group or world accessible (mode %04o); chmod 600 it", path, mode)
	}
	return store, nil
}

func (c *Config) verifyModel() bool {
	return c.VerifyResponseModel == nil || *c.VerifyResponseModel
}

func (c *Config) dialTimeout() time.Duration {
	if c.DialTimeoutMS > 0 {
		return time.Duration(c.DialTimeoutMS) * time.Millisecond
	}
	return 2 * time.Second
}

func (c *Config) maxUpload() int64 {
	if c.MaxUploadBytes > 0 {
		return int64(c.MaxUploadBytes)
	}
	return 32 << 20
}

func (c *Config) headerTimeout() time.Duration {
	if c.ResponseHeaderTimeoutMS > 0 {
		return time.Duration(c.ResponseHeaderTimeoutMS) * time.Millisecond
	}
	return 10 * time.Minute
}

// current holds the live config. Swapped wholesale on reload so a request
// either sees the old routing table or the new one, never a half-applied mix.
var current atomic.Pointer[Config]

// httpClient serves both the proxy path and the key verifier.
var httpClient *http.Client

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	// Reject unknown fields: a typo in a key would otherwise be silently
	// ignored and leave the router doing something other than what the file
	// appears to say.
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		return nil, fmt.Errorf("listen is required")
	}
	if len(c.Tiers) == 0 {
		return nil, fmt.Errorf("at least one tier is required")
	}
	for name, t := range c.Tiers {
		if t.BaseURL == "" || t.Model == "" {
			return nil, fmt.Errorf("tier %q needs both base_url and model", name)
		}
		u, err := url.Parse(t.BaseURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("tier %q has an unusable base_url %q", name, t.BaseURL)
		}
		if t.Kind != "" && t.Kind != kindChat && t.Kind != kindTranscription {
			return nil, fmt.Errorf("tier %q has unknown kind %q (want %q or %q)",
				name, t.Kind, kindChat, kindTranscription)
		}
		if t.ContextLength < 0 {
			return nil, fmt.Errorf("tier %q has a negative context_length", name)
		}
		if t.ContextLength > 0 && t.transcription() {
			return nil, fmt.Errorf("tier %q: context_length applies only to chat tiers", name)
		}
	}
	if c.MaxUploadBytes < 0 {
		return nil, fmt.Errorf("max_upload_bytes must not be negative")
	}
	if err := c.loadCredentials(); err != nil {
		return nil, err
	}
	return &c, nil
}

// loadCredentials checks the front-door settings and reads the key file. A
// config that names no way to check a key is refused rather than served open:
// only allow_unauthenticated runs without keys.
func (c *Config) loadCredentials() error {
	// Go does not expand "~", and a silent "file not found" would be worse.
	if c.ClientKeyFile != "" && !filepath.IsAbs(c.ClientKeyFile) {
		return fmt.Errorf("client_key_file must be an absolute path (\"~\" is not expanded), not %q", c.ClientKeyFile)
	}
	if c.AllowUnauthenticated {
		var set []string
		for _, s := range []struct {
			name    string
			present bool
		}{
			{"client_api_key", c.ClientAPIKey != ""},
			{"client_api_key_env", c.ClientAPIKeyEnv != ""},
			{"client_api_keys", c.ClientAPIKeys != nil},
			{"client_key_file", c.ClientKeyFile != ""},
			{"client_key_verifier", c.Verifier != nil},
		} {
			if s.present {
				set = append(set, s.name)
			}
		}
		if len(set) > 0 {
			return fmt.Errorf("allow_unauthenticated cannot be combined with %s: remove one or the other",
				strings.Join(set, ", "))
		}
		log.Printf("WARNING: allow_unauthenticated is set, no API key is required")
		return nil
	}
	if len(c.clientKeys()) == 0 && c.ClientAPIKeyEnv == "" && c.ClientKeyFile == "" && c.Verifier == nil {
		return errors.New("no client key is configured: add client_key_file, client_api_keys, " +
			"client_api_key, client_api_key_env or client_key_verifier, " +
			"or set allow_unauthenticated to true to run without keys")
	}
	if c.ClientKeyFile != "" {
		keys, err := loadKeyStore(c.ClientKeyFile)
		if err != nil {
			return fmt.Errorf("client_key_file: %w", err)
		}
		c.keys = keys
	}
	if len(c.keySources()) == 0 {
		// Only an unset client_api_key_env gets here. It loads, and it fails
		// closed, so say why everything is about to be refused.
		log.Printf("WARNING: client_api_key_env names an unset or empty variable and nothing else " +
			"checks keys: every request will be refused")
	}
	return nil
}

// watch reloads the config when it, or the key file it names, changes. A bad
// edit is logged and ignored: a typo must not take down working routing.
func watch(path string, every time.Duration) {
	w := newWatcher(path)
	for {
		time.Sleep(every)
		w.poll()
	}
}

// fileStamp changes whenever a file is rewritten.
func fileStamp(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "missing"
	}
	return stampOf(fi)
}

func stampOf(fi os.FileInfo) string {
	return fmt.Sprintf("%d-%d", fi.ModTime().UnixNano(), fi.Size())
}

// A watcher remembers the config file and the key file as last looked at. It
// knows the key file only from the last config that loaded.
type watcher struct {
	path, keyPath   string // keyPath is "" when no key file is in use
	stamp, keyStamp string
}

func newWatcher(path string) *watcher {
	w := &watcher{path: path, stamp: fileStamp(path)}
	if c := current.Load(); c != nil {
		w.follow(c)
	}
	return w
}

// follow takes up the key file c names. The stamp is the one taken as c's keys
// were read, so a write that landed since is still noticed.
func (w *watcher) follow(c *Config) {
	w.keyPath, w.keyStamp = c.ClientKeyFile, ""
	if c.keys != nil {
		w.keyStamp = c.keys.stamp
	}
}

// poll reloads if either file has changed.
func (w *watcher) poll() {
	stamp, keyStamp := fileStamp(w.path), ""
	if w.keyPath != "" {
		keyStamp = fileStamp(w.keyPath)
	}
	if stamp == w.stamp && keyStamp == w.keyStamp {
		return
	}
	w.stamp, w.keyStamp = stamp, keyStamp
	c, err := loadConfig(w.path)
	if err != nil {
		log.Printf("reload REFUSED, keeping previous routing: %v", err)
		return
	}
	current.Store(c)
	w.follow(c)
	log.Printf("reloaded: %s", describe(c))
}

func describe(c *Config) string {
	names := make([]string, 0, len(c.Tiers))
	for n := range c.Tiers {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		t := c.Tiers[n]
		line := fmt.Sprintf("%s -> %s [%s]", n, t.BaseURL, t.Model)
		if t.transcription() {
			line += " (" + kindTranscription + ")"
		}
		if t.ContextLength > 0 {
			line += fmt.Sprintf(" (context %d)", t.ContextLength)
		}
		if t.LogBodies != nil && !*t.LogBodies {
			line += " (bodies not logged)"
		}
		parts = append(parts, line)
	}
	out := strings.Join(parts, ", ")
	if c.keys != nil {
		out += fmt.Sprintf("; keys: %d in key file", len(c.keys.digests))
	}
	return out
}

func writeErr(w http.ResponseWriter, status int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// OpenAI's error envelope, so existing clients surface it as an error
	// instead of a parse failure.
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "router_error"},
	})
}

// unleak replaces the backend's model name with the tier the client asked
// for, anywhere it appears as a "model" or "system_fingerprint" value.
//
// Without this the tier abstraction is only as good as a coincidence: LM
// Studio's identifiers happen to BE "amazing" and "great", so its echo looked
// clean, while Splash correctly echoed "incoai/Qwen3.8-27B-Splash" and told
// every client what was really behind the tier.
//
// Only an exact match on those keys is replaced, so generated text that
// happens to mention a model name is never altered — the router rewrites
// metadata, never content.
func unleak(v any, from, to string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			// Synthetic names are rewritten too: oMLX opens a stream with a
			// keepalive frame whose model is literally "keepalive", which
			// otherwise reaches the client as a model name it never asked for.
			if s, ok := val.(string); ok && (s == from || syntheticStreamModel(s)) &&
				(k == "model" || k == "system_fingerprint") {
				t[k] = to
				continue
			}
			t[k] = unleak(val, from, to)
		}
		return t
	case []any:
		for i := range t {
			t[i] = unleak(t[i], from, to)
		}
		return t
	}
	return v
}

// streamBody replays any bytes a peek consumed ahead of the remaining body.
func streamBody(head []byte, rest io.Reader) io.Reader {
	if len(head) == 0 {
		return rest
	}
	return io.MultiReader(bytes.NewReader(head), rest)
}

// documentModel reads the top-level "model" of a JSON reply, "" if absent or
// unparseable. Top level only: nested copies echo the same value, and a
// "model" buried in generated content must not be mistaken for the answer.
func documentModel(raw []byte) string {
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return doc.Model
}

// syntheticStreamModel reports whether a streamed event names a placeholder
// rather than the model that will actually answer. oMLX opens a stream with a
// keepalive frame carrying `"model":"keepalive","created":0`, and taking that
// at face value made the substitution guard refuse every streaming request to
// the `instant` tier. Treat such a frame as "keep looking", not as an answer.
func syntheticStreamModel(m string) bool {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "keepalive", "ping", "heartbeat":
		return true
	}
	return false
}

// peekStreamModel reads an event stream only as far as the first data: event
// that names a model, and returns the bytes it consumed so they can be
// replayed. This has to happen before the status line is written, because
// after a 200 there is no way to turn the reply into an error.
func peekStreamModel(src io.Reader) ([]byte, string) {
	br := bufio.NewReaderSize(src, 64*1024)
	var head []byte
	// Scan a few events: the real model name can sit behind a synthetic
	// keepalive pre-roll. If none of them names a real model we return "",
	// and the caller skips the check rather than refusing valid traffic --
	// a genuine substitution still shows up on the frames that follow.
	for i := 0; i < 16; i++ {
		line, err := br.ReadBytes('\n')
		head = append(head, line...)
		if body, found := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:")); found {
			payload := bytes.TrimLeft(body, " ")
			if m := documentModel(payload); m != "" && !syntheticStreamModel(m) {
				return append(head, drain(br)...), m
			}
		}
		if err != nil {
			break
		}
	}
	return append(head, drain(br)...), ""
}

// drain returns whatever the reader already buffered, so a peek never strands
// bytes that the caller still has to relay.
func drain(br *bufio.Reader) []byte {
	if n := br.Buffered(); n > 0 {
		buf := make([]byte, n)
		br.Read(buf)
		return buf
	}
	return nil
}

// rewriteJSON applies unleak to a JSON document, reporting whether it is still
// usable. Anything that does not parse is passed through untouched: a relay
// must never corrupt a body it does not understand.
func rewriteJSON(raw []byte, from, to string) ([]byte, bool) {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw, false
	}
	out, err := json.Marshal(unleak(doc, from, to))
	if err != nil {
		return raw, false
	}
	return out, true
}

// relaySSE copies an event stream, rewriting each data: payload as it goes.
// Line at a time and flushed per line, so streaming stays streaming; a
// bufio.Reader rather than a Scanner because one chunk can exceed any token
// limit a Scanner would impose.
func relaySSE(dst io.Writer, src io.Reader, from, to string) (int64, error) {
	br := bufio.NewReaderSize(src, 64*1024)
	var written int64
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			out := line
			// Keep the exact terminator so the framing is byte-identical.
			body := line
			term := []byte{}
			for len(body) > 0 && (body[len(body)-1] == '\n' || body[len(body)-1] == '\r') {
				term = append([]byte{body[len(body)-1]}, term...)
				body = body[:len(body)-1]
			}
			if after, found := bytes.CutPrefix(body, []byte("data:")); found {
				payload := bytes.TrimLeft(after, " ")
				if rewritten, ok := rewriteJSON(payload, from, to); ok {
					out = append(append([]byte("data: "), rewritten...), term...)
				}
			}
			n, werr := dst.Write(out)
			written += int64(n)
			if werr != nil {
				return written, werr
			}
		}
		if err != nil {
			if err == io.EOF {
				return written, nil
			}
			return written, err
		}
	}
}

// cappedBuffer keeps at most limit bytes and remembers that it dropped the
// rest, so a captured response is never silently partial.
type cappedBuffer struct {
	limit   int
	b       []byte
	dropped bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.limit - len(c.b)
	switch {
	case room <= 0:
		c.dropped = len(p) > 0 || c.dropped
	case len(p) <= room:
		c.b = append(c.b, p...)
	default:
		c.b = append(c.b, p[:room]...)
		c.dropped = true
	}
	return len(p), nil
}

// flushWriter pushes every chunk straight to the client. Without this, SSE
// tokens would sit in a buffer and streaming would arrive in lumps.
type flushWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

// hop-by-hop headers must not be forwarded.
var hopByHop = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true,
}

// authOpen is the audit record's "auth" when no key is required.
const authOpen = "open"

// authorized reports whether r may be served, and what let it in: "open", or
// the name of the KeySource that accepted its bearer. No sources and no
// allow_unauthenticated accepts nothing: an empty list never means open.
func authorized(c *Config, r *http.Request) (string, bool) {
	if c.AllowUnauthenticated {
		return authOpen, true
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	for _, source := range c.keySources() {
		if source.Check(got) {
			return source.Name(), true
		}
	}
	return "", false
}

// admit is the front door of every route that needs a key. It answers and
// audits a refusal itself, so that the caller only has to return.
func admit(w http.ResponseWriter, r *http.Request, c *Config, rec map[string]any, start time.Time) bool {
	source, ok := authorized(c, r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "invalid or missing API key")
		// A rejected key is the most interesting line in the file: it
		// records who tried, from where, with which key ID.
		finish(rec, start, http.StatusUnauthorized, "denied")
		return false
	}
	if rec != nil {
		rec["auth"] = source
	}
	return true
}

// target maps an incoming path onto the backend. base_url carries the version
// prefix, so /v1/chat/completions becomes <base_url>/chat/completions.
func target(base, path string) string {
	return strings.TrimRight(base, "/") + strings.TrimPrefix(path, "/v1")
}

// An uploadedFile is what the audit log keeps of a file part: who sent what,
// how big, and a hash to match it against the original. The bytes themselves
// are never recorded.
type uploadedFile struct {
	Field       string `json:"field"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	Bytes       int64  `json:"bytes"`
	SHA256      string `json:"sha256"`
}

// A multipartForm is what routing needs to know about an upload: every
// non-file field, and a summary of each file.
type multipartForm struct {
	fields map[string][]string
	files  []uploadedFile
}

// multipartBoundary reports whether the request is a multipart/form-data
// upload, and its boundary. Detection is by Content-Type alone, before any
// body is read, so the upload cap can be applied to exactly these requests.
func multipartBoundary(r *http.Request) (string, bool) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return "", false
	}
	return params["boundary"], true
}

// parseMultipart reads the fields and file summaries out of an upload. It uses
// NextRawPart so quoted-printable parts are never decoded: nothing here may
// alter bytes that will be forwarded. On error it still returns what it parsed
// so far, which the audit log can use.
func parseMultipart(body []byte, boundary string) (*multipartForm, error) {
	form := &multipartForm{fields: map[string][]string{}, files: []uploadedFile{}}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := mr.NextRawPart()
		if err == io.EOF {
			return form, nil
		}
		if err != nil {
			return form, err
		}
		if part.FileName() == "" {
			val, err := io.ReadAll(part)
			if err != nil {
				return form, err
			}
			form.fields[part.FormName()] = append(form.fields[part.FormName()], string(val))
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, part)
		if err != nil {
			return form, err
		}
		form.files = append(form.files, uploadedFile{
			Field:       part.FormName(),
			Filename:    part.FileName(),
			ContentType: part.Header.Get("Content-Type"),
			Bytes:       n,
			SHA256:      hex.EncodeToString(h.Sum(nil)),
		})
	}
}

// rewriteMultipart re-encodes an upload for the backend: the "model" field
// becomes the backend's model name and, if format is set, "response_format"
// becomes that. Every other part is copied with its headers and content bytes
// untouched, and the client's boundary is kept so the body stays as close to
// what was sent as the format allows. Part headers are written in sorted
// order, which may differ from the original; the content never does.
func rewriteMultipart(body []byte, boundary, model, format string) ([]byte, string, error) {
	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	// A boundary the writer will not accept (it is stricter than the RFC about
	// length and characters) falls back to the writer's own random one. Still
	// correct, since the Content-Type below names whichever is in use.
	if err := mw.SetBoundary(boundary); err != nil {
		log.Printf("multipart: keeping own boundary, client's is not reusable: %v", err)
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", err
		}
		var replace *string
		if part.FileName() == "" {
			switch part.FormName() {
			case "model":
				replace = &model
			case "response_format":
				if format != "" {
					replace = &format
				}
			}
		}
		hdr := part.Header
		if replace != nil {
			// The new value is written as-is, so a transfer encoding that
			// described the old one would now be a lie.
			hdr.Del("Content-Transfer-Encoding")
		}
		w, err := mw.CreatePart(hdr)
		if err != nil {
			return nil, "", err
		}
		if replace != nil {
			if _, err := io.Copy(io.Discard, part); err != nil {
				return nil, "", err
			}
			_, err = io.WriteString(w, *replace)
		} else {
			_, err = io.Copy(w, part)
		}
		if err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	ctype := mime.FormatMediaType("multipart/form-data", map[string]string{"boundary": mw.Boundary()})
	if ctype == "" {
		ctype = "multipart/form-data; boundary=" + mw.Boundary()
	}
	return out.Bytes(), ctype, nil
}

// truthy reads a form boolean the way the backends do, loosely.
func truthy(v string) bool {
	if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
		return b
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "on":
		return true
	}
	return false
}

// formAuditFields is the text fields of an upload as stored in an audit
// record, each value cut to max bytes. Single values stay scalars.
func formAuditFields(fields map[string][]string, max int) map[string]any {
	req := map[string]any{}
	for name, vals := range fields {
		cut := make([]string, len(vals))
		for i, v := range vals {
			if len(v) > max {
				v = v[:max]
			}
			cut[i] = v
		}
		if len(cut) == 1 {
			req[name] = cut[0]
		} else {
			req[name] = cut
		}
	}
	return req
}

// auditBody picks how a request body is stored. Raw JSON only when it really is
// JSON: json.Marshal fails on an invalid RawMessage, and a record that cannot
// be marshalled is silently dropped, which loses exactly the malformed requests
// worth seeing.
func auditBody(body []byte, max int) (v any, truncated bool) {
	if len(body) > max {
		return string(body[:max]), true
	}
	if json.Valid(body) {
		return json.RawMessage(body), false
	}
	return string(body), false
}

// newHTTPClient builds the client for the proxy path and the key verifier.
func newHTTPClient(c *Config) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: c.dialTimeout()}).DialContext,
			ResponseHeaderTimeout: c.headerTimeout(),
			// Asking for gzip would invite the backend to buffer a stream
			// before compressing it, which is exactly what SSE must not do.
			DisableCompression: true,
		},
		// No overall deadline: a long generation is not a stuck one.
		Timeout: 0,
	}
}

func main() {
	// Before flag.Parse: "keys" is a command with flags of its own, and it
	// starts no server.
	if len(os.Args) > 1 && os.Args[1] == "keys" {
		os.Exit(runKeys(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	configPath := flag.String("config", "", "path to the routing config (required)")
	flag.Parse()
	if *configPath == "" {
		log.Fatal("--config is required")
	}
	c, err := loadConfig(*configPath)
	if err != nil {
		// A missing or invalid key file is fatal here too, as a bad config is.
		// That is safe only because `llm-router keys` is the key file's one
		// writer and it validates before renaming a new file into place.
		log.Fatalf("config: %v", err)
	}
	current.Store(c)
	if c.Audit != nil && c.Audit.Dir != "" {
		audit, err = newAuditLog(c.Audit)
		if err != nil {
			log.Fatalf("audit: %v", err)
		}
	}
	go watch(*configPath, 2*time.Second)

	httpClient = newHTTPClient(c)

	srv := &http.Server{
		Addr:    c.Listen,
		Handler: newMux(),
		// Both zero on purpose: a request may stream for an hour, and a
		// write deadline would cut a long generation off mid-sentence.
		ReadTimeout:  0,
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}
	log.Printf("llm-router on %s", c.Listen)
	log.Printf("routing: %s", describe(c))
	if audit != nil {
		log.Printf("audit: %s, retain %d days, bodies=%v, responses=%v",
			c.Audit.Dir, c.Audit.retain(), c.Audit.bodies(), c.Audit.LogResponses)
	} else {
		log.Printf("audit: DISABLED (no audit.dir configured)")
	}
	log.Fatal(srv.ListenAndServe())
}

// newMux registers every route. It reads the live config, audit log and client
// through the package globals on each request, so a reload takes effect
// without rebuilding the mux.
func newMux() *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	// What the router believes right now. Credentials are never echoed, but
	// the reply names every backend's address and real model -- exactly what
	// the tier abstraction keeps from clients -- so it sits behind the same
	// front door as every routed request, and is audited like one.
	mux.HandleFunc("/_tiers", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cfg := current.Load()
		rec := record(cfg, r)
		if !admit(w, r, cfg, rec, start) {
			return
		}
		defer finish(rec, start, http.StatusOK, "ok")
		out := map[string]any{}
		for n, t := range cfg.Tiers {
			tier := map[string]any{"base_url": t.BaseURL, "model": t.Model, "kind": t.kind(),
				"log_bodies": tierBodies(t, cfg.Audit)}
			if t.ContextLength > 0 {
				tier["context_length"] = t.ContextLength
			}
			out[n] = tier
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"tiers": out})
	})

	// Clients discover models here — Open WebUI builds its model list from
	// it — so it must advertise the tiers, not whatever the backends call
	// themselves.
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cfg := current.Load()
		rec := record(cfg, r)
		if !admit(w, r, cfg, rec, start) {
			return
		}
		defer finish(rec, start, http.StatusOK, "ok")
		names := make([]string, 0, len(cfg.Tiers))
		for n := range cfg.Tiers {
			names = append(names, n)
		}
		sort.Strings(names)
		data := make([]map[string]any, 0, len(names))
		for _, n := range names {
			data = append(data, map[string]any{
				"id": n, "object": "model", "created": 0, "owned_by": "llm-router",
			})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	})

	// LM Studio's native model list. Clients written for LM Studio, such as
	// OpenClaw's lmstudio provider, read it instead of /v1/models: they list
	// the `llm` entries by `key`, and before each request they check
	// loaded_instances[].config.context_length, asking LM Studio to load the
	// model (POST /api/v1/models/load, which the router does not serve) when
	// no loaded instance is large enough. So every chat tier is advertised
	// as loaded, with its configured context_length. A tier without one
	// still appears, but with no window to report. Transcription tiers are
	// left out: LM Studio has no entry type for them.
	mux.HandleFunc("/api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cfg := current.Load()
		rec := record(cfg, r)
		if !admit(w, r, cfg, rec, start) {
			return
		}
		defer finish(rec, start, http.StatusOK, "ok")
		names := make([]string, 0, len(cfg.Tiers))
		for n, t := range cfg.Tiers {
			if !t.transcription() {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		models := make([]map[string]any, 0, len(names))
		for _, n := range names {
			instance := map[string]any{"id": n}
			entry := map[string]any{
				"type": "llm", "publisher": "llm-router", "key": n, "display_name": n,
			}
			if ctx := cfg.Tiers[n].ContextLength; ctx > 0 {
				instance["config"] = map[string]any{"context_length": ctx}
				entry["max_context_length"] = ctx
			}
			entry["loaded_instances"] = []map[string]any{instance}
			models = append(models, entry)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"models": models})
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cfg := current.Load()
		rec := record(cfg, r)
		if !admit(w, r, cfg, rec, start) {
			return
		}
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusNotFound,
				"%s %s is not routed; this router serves GET /v1/models, GET /api/v1/models and POST endpoints carrying a \"model\" field",
				r.Method, r.URL.Path)
			finish(rec, start, http.StatusNotFound, "not_routed")
			return
		}
		// An upload is recognised by its Content-Type, before the body is
		// read, so the cap below applies to exactly those requests.
		boundary, isMultipart := multipartBoundary(r)
		src := r.Body
		if isMultipart {
			src = http.MaxBytesReader(w, r.Body, cfg.maxUpload())
		}
		body, err := io.ReadAll(src)
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeErr(w, http.StatusRequestEntityTooLarge,
					"upload exceeds the %d byte limit", tooBig.Limit)
				finish(rec, start, http.StatusRequestEntityTooLarge, "too_large")
				return
			}
			writeErr(w, http.StatusBadRequest, "could not read request body: %v", err)
			finish(rec, start, http.StatusBadRequest, "unreadable_body")
			return
		}
		if rec != nil {
			rec["req_bytes"] = len(body)
		}

		var requested string
		var form *multipartForm
		var fields map[string]json.RawMessage
		if isMultipart {
			var perr error
			form, perr = parseMultipart(body, boundary)
			if rec != nil {
				// File metadata always, and never the audio itself. The text
				// fields (prompt, language, ...) are the part that shows what
				// was asked for, so they follow the same log_bodies switch as
				// a JSON prompt does.
				rec["files"] = form.files
				if cfg.Audit != nil && cfg.Audit.bodies() {
					rec["request"] = formAuditFields(form.fields, cfg.Audit.maxBody())
				}
			}
			if perr != nil {
				writeErr(w, http.StatusBadRequest, "request body is not valid multipart/form-data: %v", perr)
				finish(rec, start, http.StatusBadRequest, "bad_multipart")
				return
			}
			models := form.fields["model"]
			if len(models) > 1 {
				writeErr(w, http.StatusBadRequest, "request has more than one \"model\" field")
				finish(rec, start, http.StatusBadRequest, "bad_multipart")
				return
			}
			if len(models) == 1 {
				requested = models[0]
			}
		} else {
			if rec != nil && cfg.Audit != nil && cfg.Audit.bodies() {
				// The prompt itself, as raw JSON so it stays structured in
				// the record rather than becoming an escaped blob. Truncated
				// with a marker so a record is never silently partial.
				v, truncated := auditBody(body, cfg.Audit.maxBody())
				rec["request"] = v
				if truncated {
					rec["request_truncated"] = true
				}
			}
			// Decode into raw values so every field but "model" is forwarded
			// byte-for-byte: no number reformatting, no dropped keys.
			if err := json.Unmarshal(body, &fields); err != nil {
				writeErr(w, http.StatusBadRequest, "request body is not a JSON object: %v", err)
				finish(rec, start, http.StatusBadRequest, "bad_json")
				return
			}
			if raw, ok := fields["model"]; ok {
				json.Unmarshal(raw, &requested)
			}
		}
		if requested == "" {
			writeErr(w, http.StatusBadRequest, "request has no \"model\" field to route on")
			finish(rec, start, http.StatusBadRequest, "no_model")
			return
		}
		tier, ok := cfg.Tiers[requested]
		if !ok {
			names := make([]string, 0, len(cfg.Tiers))
			for n := range cfg.Tiers {
				names = append(names, n)
			}
			sort.Strings(names)
			writeErr(w, http.StatusNotFound,
				"unknown model %q; this router serves: %s", requested, strings.Join(names, ", "))
			if rec != nil {
				rec["tier"] = requested
			}
			finish(rec, start, http.StatusNotFound, "unknown_tier")
			return
		}
		if rec != nil {
			rec["tier"] = requested
			rec["backend"] = tier.BaseURL
			rec["backend_model"] = tier.Model
			// The tier's log_bodies applies from here on; anything rejected
			// earlier was recorded under the audit-wide setting. Only body
			// content is touched: files, sizes and outcome always stay.
			if cfg.Audit != nil {
				switch {
				case !tierBodies(tier, cfg.Audit):
					delete(rec, "request")
					delete(rec, "request_truncated")
				case !cfg.Audit.bodies():
					if isMultipart {
						rec["request"] = formAuditFields(form.fields, cfg.Audit.maxBody())
					} else {
						v, truncated := auditBody(body, cfg.Audit.maxBody())
						rec["request"] = v
						if truncated {
							rec["request_truncated"] = true
						}
					}
				}
			}
		}
		// Which endpoint a tier may be used on is part of its definition. A chat
		// tier handed to the audio path used to reach the backend, which
		// answered 200 with an error document (or a 404/422 naming its own
		// internals); refusing here keeps backend text out of the reply and the
		// audit outcome honest.
		if tier.transcription() {
			switch {
			case r.URL.Path != transcriptionPath:
				writeErr(w, http.StatusBadRequest,
					"tier %q is a transcription tier: POST %s with a multipart/form-data body", requested, transcriptionPath)
				finish(rec, start, http.StatusBadRequest, "wrong_endpoint")
				return
			case !isMultipart:
				writeErr(w, http.StatusBadRequest,
					"tier %q: transcription requests must be multipart/form-data", requested)
				finish(rec, start, http.StatusBadRequest, "bad_multipart")
				return
			}
		} else if isMultipart || strings.HasPrefix(r.URL.Path, "/v1/audio/") {
			writeErr(w, http.StatusBadRequest,
				"tier %q is a chat tier: send JSON to its chat endpoints such as /v1/chat/completions; audio transcription is served by a transcription tier at %s",
				requested, transcriptionPath)
			finish(rec, start, http.StatusBadRequest, "wrong_endpoint")
			return
		}

		// response_format: the backend always answers JSON whatever is asked,
		// so the router supports what it can honour. "text" is plain text
		// derived from that JSON; everything else needs a backend that renders
		// it, and failing loudly beats returning JSON to a client expecting SRT.
		var wantText, streaming bool
		if tier.transcription() {
			formats := form.fields["response_format"]
			if len(formats) > 1 {
				writeErr(w, http.StatusBadRequest, "request has more than one \"response_format\" field")
				finish(rec, start, http.StatusBadRequest, "bad_multipart")
				return
			}
			if len(formats) == 1 {
				switch formats[0] {
				case "", "json":
				case "text":
					wantText = true
				default:
					writeErr(w, http.StatusBadRequest,
						"tier %q supports response_format \"json\" and \"text\", not %q", requested, formats[0])
					finish(rec, start, http.StatusBadRequest, "unsupported_format")
					return
				}
			}
			for _, v := range form.fields["stream"] {
				streaming = streaming || truthy(v)
			}
		}

		var outBody []byte
		var outType string
		if isMultipart {
			format := ""
			if wantText {
				// Ask the backend for JSON and derive the text from it.
				format = "json"
			}
			outBody, outType, err = rewriteMultipart(body, boundary, tier.Model, format)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "request body is not valid multipart/form-data: %v", err)
				finish(rec, start, http.StatusBadRequest, "bad_multipart")
				return
			}
		} else {
			// The one rewrite that makes tiers work.
			renamed, err := json.Marshal(tier.Model)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "could not encode model name: %v", err)
				finish(rec, start, http.StatusInternalServerError, "encode_failed")
				return
			}
			fields["model"] = renamed
			outBody, err = json.Marshal(fields)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "could not re-encode request: %v", err)
				finish(rec, start, http.StatusInternalServerError, "encode_failed")
				return
			}
			outType = "application/json"
		}

		dest := target(tier.BaseURL, r.URL.Path)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, dest, bytes.NewReader(outBody))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not build backend request: %v", err)
			finish(rec, start, http.StatusInternalServerError, "build_failed")
			return
		}
		for name, values := range r.Header {
			canonical := http.CanonicalHeaderKey(name)
			// Authorization is replaced with the backend's own credential;
			// Content-Length is recomputed after the model rewrite; and
			// Accept-Encoding is dropped so a backend cannot gzip — and
			// therefore buffer — a stream the client is waiting on token by
			// token.
			if hopByHop[canonical] || canonical == "Authorization" ||
				canonical == "Content-Length" || canonical == "Accept-Encoding" {
				continue
			}
			for _, v := range values {
				req.Header.Add(name, v)
			}
		}
		req.Header.Set("Content-Type", outType)
		req.ContentLength = int64(len(outBody))
		if k := tier.key(); k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			// Name the tier AND the backend: when this fires, the question is
			// always "which box is down", and a bare proxy error hides it.
			writeErr(w, http.StatusBadGateway,
				"tier %q backend %s is not answering: %v", requested, tier.BaseURL, err)
			if rec != nil {
				rec["error"] = err.Error()
			}
			finish(rec, start, http.StatusBadGateway, "backend_unreachable")
			return
		}
		defer resp.Body.Close()

		// Does the reply need the backend's name taken back out? Only when the
		// backend calls the model something else, and only for bodies we can
		// parse. Rewriting changes the length, so Content-Length cannot be
		// forwarded verbatim.
		ctype := resp.Header.Get("Content-Type")
		isSSE := strings.Contains(ctype, "text/event-stream")
		isJSON := strings.Contains(ctype, "application/json")
		//
		// Not for a transcription tier: its replies name no model, so there is
		// nothing to rewrite, and the substitution peek below would hold back up
		// to 16 lines of an event stream looking for one.
		unleaking := !tier.transcription() && tier.Model != requested && (isSSE || isJSON)

		// Whether to assert the backend answered as the model we asked for.
		// Only for successful, parseable replies: an error body has no model
		// to check.
		checking := !tier.transcription() && cfg.verifyModel() && resp.StatusCode < 400 && (isSSE || isJSON)

		// response_format=text: only a successful, non-streamed JSON reply is
		// converted. An error keeps its envelope and status so the client sees
		// what went wrong, and a stream has no single text to return.
		convertText := wantText && !streaming && resp.StatusCode >= 200 && resp.StatusCode < 300 && isJSON

		// A transcription reply's "language" is normalised to an ISO 639-1
		// code. Streams and error bodies are left alone, and so is a reply
		// already headed for text conversion.
		normalizeLang := tier.transcription() && !streaming && !convertText &&
			resp.StatusCode >= 200 && resp.StatusCode < 300 && isJSON

		var buffered []byte
		var converted bool
		var langNormalized bool
		var sseHead []byte
		var served string

		switch {
		case convertText:
			raw, readErr := io.ReadAll(resp.Body)
			buffered = raw
			if readErr == nil {
				var doc struct {
					Text *string `json:"text"`
				}
				// No string "text" means this is not the reply we know how to
				// convert, so it goes through untouched.
				if json.Unmarshal(raw, &doc) == nil && doc.Text != nil {
					buffered = append([]byte{}, *doc.Text...)
					converted = true
				}
			}
		case normalizeLang:
			// One bounded document, so buffering it delays nothing. A body
			// that needs no change is sent back exactly as it arrived.
			raw, readErr := io.ReadAll(resp.Body)
			buffered = raw
			if readErr == nil {
				if out, ok := normalizeLanguage(raw); ok {
					buffered = out
					langNormalized = true
				}
			}
		case (unleaking || checking) && !isSSE:
			// A non-streamed reply is one bounded JSON document, so buffer it,
			// inspect, rewrite, and send a correct Content-Length. Nothing is
			// being streamed here, so nothing is delayed by waiting for it.
			raw, readErr := io.ReadAll(resp.Body)
			if readErr == nil {
				served = documentModel(raw)
				if unleaking {
					buffered, _ = rewriteJSON(raw, tier.Model, requested)
				} else {
					buffered = raw
				}
			} else {
				buffered = raw
			}
		case checking && isSSE:
			// Peek just far enough to read the model out of the first event,
			// BEFORE the status line goes out — once a 200 is written we can
			// no longer turn the reply into an error. The peeked bytes are
			// replayed, so nothing is lost and nothing is buffered beyond the
			// first event.
			sseHead, served = peekStreamModel(resp.Body)
		}

		// A backend that answers as a different model is serving something
		// other than the tier that was asked for. LM Studio does exactly this
		// when the requested identifier is not loaded: on 2026-10-18 `amazing`
		// crashed and every request for it was quietly answered by `great`,
		// with nothing downstream any the wiser. Fail loudly instead.
		if checking && served != "" && served != requested && served != tier.Model {
			writeErr(w, http.StatusBadGateway,
				"tier %q: backend %s answered as model %q, expected %q — the tier's model is probably not loaded",
				requested, tier.BaseURL, served, tier.Model)
			if rec != nil {
				rec["served_model"] = served
			}
			finish(rec, start, http.StatusBadGateway, "model_substituted")
			log.Printf("REFUSED substitution: tier %q expected %q, backend %s answered %q",
				requested, tier.Model, tier.BaseURL, served)
			return
		}

		for name, values := range resp.Header {
			canonical := http.CanonicalHeaderKey(name)
			if hopByHop[canonical] {
				continue
			}
			if (unleaking || converted || langNormalized) && canonical == "Content-Length" {
				continue
			}
			if converted && canonical == "Content-Type" {
				continue
			}
			for _, v := range values {
				w.Header().Add(name, v)
			}
		}
		// Tell anything in front of us not to buffer the stream either.
		w.Header().Set("X-Accel-Buffering", "no")
		if buffered != nil {
			w.Header().Set("Content-Length", fmt.Sprint(len(buffered)))
		}
		status := resp.StatusCode
		if converted {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			status = http.StatusOK
		}
		w.WriteHeader(status)
		f, _ := w.(http.Flusher)
		var dst io.Writer = flushWriter{w: w, f: f}
		var capture *cappedBuffer
		if rec != nil && cfg.Audit != nil && cfg.Audit.LogResponses && (tier.LogBodies == nil || *tier.LogBodies) {
			capture = &cappedBuffer{limit: cfg.Audit.maxBody()}
			dst = io.MultiWriter(dst, capture)
		}
		var n int64
		switch {
		case buffered != nil:
			m, _ := dst.Write(buffered)
			n = int64(m)
		case unleaking && isSSE:
			n, _ = relaySSE(dst, streamBody(sseHead, resp.Body), tier.Model, requested)
		default:
			n, _ = io.Copy(dst, streamBody(sseHead, resp.Body))
		}
		if rec != nil {
			rec["unleaked"] = unleaking
			if langNormalized {
				// Metadata, not content, so it is kept even with log_bodies off.
				rec["language_normalized"] = true
			}
		}
		if rec != nil {
			rec["resp_bytes"] = n
			if capture != nil {
				rec["response"] = string(capture.b)
				if capture.dropped {
					rec["response_truncated"] = true
				}
			}
		}
		outcome := "ok"
		if resp.StatusCode >= 400 {
			outcome = "backend_error"
		}
		finish(rec, start, resp.StatusCode, outcome)
	})

	return mux
}

// languageCodes maps language names to ISO 639-1 codes. Clients expect
// OpenAI's ISO codes in a transcription reply's "language", but some backends
// (Qwen3-ASR, for one) return the English name. Cantonese is left out on
// purpose: it has no ISO 639-1 code, so it passes through unchanged.
var languageCodes = map[string]string{
	"arabic": "ar", "bulgarian": "bg", "catalan": "ca", "chinese": "zh",
	"croatian": "hr", "czech": "cs", "danish": "da", "dutch": "nl",
	"english": "en", "estonian": "et", "filipino": "tl", "finnish": "fi",
	"french": "fr", "german": "de", "greek": "el", "hebrew": "he",
	"hindi": "hi", "hungarian": "hu", "indonesian": "id", "italian": "it",
	"japanese": "ja", "korean": "ko", "latvian": "lv", "lithuanian": "lt",
	"macedonian": "mk", "malay": "ms", "norwegian": "no", "persian": "fa",
	"polish": "pl", "portuguese": "pt", "romanian": "ro", "russian": "ru",
	"slovak": "sk", "slovenian": "sl", "spanish": "es", "swedish": "sv",
	"thai": "th", "turkish": "tr", "ukrainian": "uk", "vietnamese": "vi",
	"welsh": "cy",
}

// normalizeLanguage replaces a top-level string "language" that names a known
// language with its ISO 639-1 code. It reports false, and the caller keeps the
// original bytes, for anything else: a code, null, a missing or non-string
// field, an unknown name, or a body that is not a JSON object. Only "language"
// is replaced; every other field keeps its raw bytes.
func normalizeLanguage(raw []byte) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return nil, false
	}
	var name string
	if lang, ok := doc["language"]; !ok || json.Unmarshal(lang, &name) != nil {
		return nil, false
	}
	code, ok := languageCodes[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return nil, false
	}
	doc["language"], _ = json.Marshal(code)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep the other fields' text as the backend wrote it
	if enc.Encode(doc) != nil {
		return nil, false
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

// --- llm-router keys -------------------------------------------------------
//
// The key file's only writer. It takes no lock: a person or an agent runs one
// command at a time. The running router picks a change up through watch().
//
// Nothing here prints a hash, and nothing typed or read in is quoted back in
// an error, since any of it may be a pasted key. The one secret printed is the
// key that `add` generates.

const keysUsage = `usage: llm-router keys <command> --file <absolute path of keys.json>
  import-lmstudio --from <permissions-store.json> [--dry-run] [--replace]
  add --label <label> [--prefix sk-lr]
  add --label <label> --stdin [--replace]
  list
  revoke <id>
  check --stdin
`

// A usageError is a command line that could not be understood.
type usageError string

func (e usageError) Error() string { return string(e) }

// errNoMatch is `check` having answered "no".
var errNoMatch = errors.New("no match")

// runKeys is `llm-router keys`; args are what followed "keys". It returns the
// exit code: 0 done, 1 failed or "no", 2 a bad command line.
func runKeys(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	commands := map[string]func([]string, io.Reader, io.Writer, io.Writer) error{
		"import-lmstudio": keysImportLMStudio,
		"add":             keysAdd,
		"list":            keysList,
		"revoke":          keysRevoke,
		"check":           keysCheck,
	}
	var run func([]string, io.Reader, io.Writer, io.Writer) error
	if len(args) > 0 {
		run = commands[args[0]]
	}
	if run == nil {
		fmt.Fprint(stderr, keysUsage)
		return 2
	}
	err := run(args[1:], stdin, stdout, stderr)
	var usage usageError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errNoMatch):
		return 1
	case errors.As(err, &usage):
		fmt.Fprintf(stderr, "llm-router keys: %v\n%s", err, keysUsage)
		return 2
	}
	fmt.Fprintf(stderr, "llm-router keys: %v\n", err)
	return 1
}

// keysFlags starts a subcommand's flag set with the --file they all take.
func keysFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	// The flag package quotes the value it could not parse, so its messages
	// are thrown away.
	fs.SetOutput(io.Discard)
	return fs, fs.String("file", "", "")
}

// parseKeysFlags parses args, wanting exactly positional arguments left over.
func parseKeysFlags(fs *flag.FlagSet, file *string, args []string, positional int) error {
	if err := fs.Parse(args); err != nil {
		return usageError("could not parse the flags")
	}
	if fs.NArg() != positional {
		return usageError("wrong number of arguments")
	}
	if !filepath.IsAbs(*file) {
		return usageError("--file is required and must be an absolute path")
	}
	return nil
}

// readKeyFile reads a key file through the server's own parser.
func readKeyFile(path string) (*keyFile, *keyStore, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	f, store, err := parseKeyFile(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, store, nil
}

// editableKeyFile is readKeyFile for the commands that add keys: a missing
// file is an empty one. An invalid file is an error, never overwritten.
func editableKeyFile(path string) (*keyFile, error) {
	f, _, err := readKeyFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &keyFile{Version: keyFileVersion}, nil
	}
	return f, err
}

// index is where id sits in the file, or -1.
func (f *keyFile) index(id string) int {
	for i, e := range f.Keys {
		if e.ID == id {
			return i
		}
	}
	return -1
}

// writeKeyFile replaces path atomically, so that the server reads the old file
// or the new one and never part of one. Keys are sorted by ID, so that diffs
// stay readable.
func writeKeyFile(path string, f *keyFile, stderr io.Writer) error {
	// Renaming over a link would replace the link and leave its target, which
	// the router may be reading, as it was: a revoke that revoked nothing.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link: nothing written, point --file at the file itself", path)
	}
	sort.Slice(f.Keys, func(i, j int) bool { return f.Keys[i].ID < f.Keys[j].ID })
	if f.Keys == nil {
		f.Keys = []keyEntry{}
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	// What the server could not load is never written: at startup it is fatal.
	if _, _, err := parseKeyFile(raw); err != nil {
		return fmt.Errorf("not writing an invalid key file: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	err = writeSynced(tmp, raw)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// The change is in place by now, so failing to sync the directory is worth
	// saying but is not a failed command.
	d, err := os.Open(dir)
	if err == nil {
		err = d.Sync()
		d.Close()
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: written, but could not sync %s: %v\n", dir, err)
	}
	return nil
}

// writeSynced writes data to a mode 0600 file and flushes it to disk.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	// Set the mode outright: the umask, or a file left behind, may differ.
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// An lmStudioToken is what an import uses of one token in LM Studio's
// permissions-store.json.
type lmStudioToken struct {
	ClientIdentifier string   `json:"clientIdentifier"`
	SHA512           string   `json:"clientPasskeySHA512Base64"`
	Label            string   `json:"label"`
	CreatedAt        *float64 `json:"createdAt"` // ms since the epoch
}

var lmStudioIdentifier = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

func readLMStudioStore(path string) ([]lmStudioToken, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var store struct {
		JSON struct {
			Tokens []lmStudioToken `json:"tokens"`
		} `json:"json"`
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		return nil, fmt.Errorf("%s: %w", path, scrubJSON(err))
	}
	if store.JSON.Tokens == nil {
		return nil, fmt.Errorf("%s: no json.tokens, so not LM Studio's permissions store", path)
	}
	return store.JSON.Tokens, nil
}

func keysImportLMStudio(args []string, _ io.Reader, stdout, stderr io.Writer) error {
	fs, file := keysFlags("import-lmstudio")
	from := fs.String("from", "", "")
	dryRun := fs.Bool("dry-run", false, "")
	replace := fs.Bool("replace", false, "")
	if err := parseKeysFlags(fs, file, args, 0); err != nil {
		return err
	}
	if *from == "" {
		return usageError("--from is required")
	}
	tokens, err := readLMStudioStore(*from)
	if err != nil {
		return err
	}
	f, err := editableKeyFile(*file)
	if err != nil {
		return err
	}

	added, replaced := "added", "replaced"
	if *dryRun {
		added, replaced = "would add", "would replace"
	}
	const unchanged = "unchanged"
	// Every token is judged before anything is written: one refusal leaves the
	// key file as it was.
	var lines, refused []string
	count := map[string]int{}
	listed := map[string]bool{}
	for i, t := range tokens {
		id := "sk-lm-" + t.ClientIdentifier
		if !lmStudioIdentifier.MatchString(t.ClientIdentifier) || !keyIDPattern.MatchString(id) {
			refused = append(refused, fmt.Sprintf(
				"token %d: clientIdentifier must be letters and digits, short enough for a key id", i+1))
			continue
		}
		if listed[id] {
			refused = append(refused, id+": listed twice in the store")
			continue
		}
		listed[id] = true
		digest, err := decodeDigest(t.SHA512)
		if err != nil {
			refused = append(refused, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		entry := keyEntry{ID: id, SHA512: t.SHA512, Label: t.Label, Source: "lmstudio-import"}
		if t.CreatedAt != nil {
			entry.Created = time.UnixMilli(int64(*t.CreatedAt)).UTC().Format(time.RFC3339)
		}
		status := added
		if j := f.index(id); j < 0 {
			f.Keys = append(f.Keys, entry)
		} else if have, _ := decodeDigest(f.Keys[j].SHA512); have == digest {
			status = unchanged
		} else if *replace {
			status = replaced
			f.Keys[j] = entry
		} else {
			refused = append(refused, id+": already in the key file with a different hash (--replace overwrites it)")
			continue
		}
		count[status]++
		lines = append(lines, fmt.Sprintf("%s  %s  %s", status, id, oneLine(t.Label)))
	}
	if len(refused) > 0 {
		return fmt.Errorf("nothing written:\n  %s", strings.Join(refused, "\n  "))
	}
	if !*dryRun && count[added]+count[replaced] > 0 {
		if err := writeKeyFile(*file, f, stderr); err != nil {
			return err
		}
	}
	for _, line := range lines {
		fmt.Fprintln(stdout, line)
	}
	if *dryRun {
		fmt.Fprintf(stdout, "dry run, nothing written: %d would be added, %d unchanged, %d would be replaced\n",
			count[added], count[unchanged], count[replaced])
	} else {
		fmt.Fprintf(stdout, "%d added, %d unchanged, %d replaced\n",
			count[added], count[unchanged], count[replaced])
	}
	return nil
}

// maxKeyBytes is far more than any key: it stops a mistaken redirect.
const maxKeyBytes = 4096

// readStdinKey reads one key, without its surrounding whitespace.
func readStdinKey(stdin io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, maxKeyBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading stdin: %w", err)
	}
	if len(raw) > maxKeyBytes {
		return "", errors.New("stdin holds far more than one key")
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", errors.New("no key on stdin")
	}
	return key, nil
}

const alphanumerics = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomAlnum returns n characters drawn evenly from alphanumerics. A random
// byte past the last whole multiple of 62 is drawn again rather than folded
// in, which would favour the first few characters.
func randomAlnum(n int) (string, error) {
	const limit = 256 - 256%len(alphanumerics)
	out := make([]byte, 0, n)
	var b [1]byte
	for len(out) < n {
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		if int(b[0]) < limit {
			out = append(out, alphanumerics[int(b[0])%len(alphanumerics)])
		}
	}
	return string(out), nil
}

// newKeyEntry is a key file entry for a key being added now.
func newKeyEntry(id, secret, label, source string) keyEntry {
	digest := sha512.Sum512([]byte(secret))
	return keyEntry{
		ID:      id,
		SHA512:  base64.StdEncoding.EncodeToString(digest[:]),
		Label:   label,
		Created: time.Now().UTC().Format(time.RFC3339),
		Source:  source,
	}
}

func keysAdd(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs, file := keysFlags("add")
	label := fs.String("label", "", "")
	prefix := fs.String("prefix", "sk-lr", "")
	existing := fs.Bool("stdin", false, "")
	replace := fs.Bool("replace", false, "")
	if err := parseKeysFlags(fs, file, args, 0); err != nil {
		return err
	}
	prefixGiven := false
	fs.Visit(func(fl *flag.Flag) { prefixGiven = prefixGiven || fl.Name == "prefix" })
	switch {
	case *label == "":
		return usageError("--label is required")
	case strings.HasPrefix(*label, "-"):
		// "--label --stdin" would otherwise make a new key, labelled
		// "--stdin", and never read the one on stdin.
		return usageError("--label cannot start with \"-\": was the label left out?")
	case *existing && prefixGiven:
		return usageError("--prefix does not apply to an existing key")
	case !*existing && *replace:
		return usageError("--replace applies only with --stdin")
	}
	f, err := editableKeyFile(*file)
	if err != nil {
		return err
	}
	if *existing {
		return addExistingKey(*file, f, *label, *replace, stdin, stdout, stderr)
	}

	// The rule that bars ':' from an ID bars it from the prefix too.
	if !keyIDPattern.MatchString(*prefix) || !keyIDPattern.MatchString(*prefix+"-12345678") {
		return errors.New("--prefix must be letters, digits, '_' or '-', start with a letter or digit, and be at most 55 long")
	}
	var id string
	for id == "" || f.index(id) >= 0 {
		suffix, err := randomAlnum(8)
		if err != nil {
			return err
		}
		id = *prefix + "-" + suffix
	}
	secret, err := randomAlnum(32)
	if err != nil {
		return err
	}
	f.Keys = append(f.Keys, newKeyEntry(id, secret, *label, "generated"))
	// Stored first: a key that was shown but never saved would not work.
	if err := writeKeyFile(*file, f, stderr); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "added %s; the key follows on stdout and cannot be shown again\n", id)
	if _, err := fmt.Fprintln(stdout, id+":"+secret); err != nil {
		return fmt.Errorf("could not print the key, so revoke %s: %w", id, err)
	}
	return nil
}

// addExistingKey is `add --stdin`: it stores the hash of a key already in use.
func addExistingKey(path string, f *keyFile, label string, replace bool, stdin io.Reader, stdout, stderr io.Writer) error {
	key, err := readStdinKey(stdin)
	if err != nil {
		return err
	}
	id, secret, found := strings.Cut(key, ":")
	spaced := strings.IndexFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0
	if !found || secret == "" || spaced || !keyIDPattern.MatchString(id) {
		return fmt.Errorf("stdin must hold one key shaped <id>:<secret>, where the id matches %s", keyIDPattern)
	}
	entry := newKeyEntry(id, secret, label, "stdin")
	status := "added"
	if i := f.index(id); i < 0 {
		f.Keys = append(f.Keys, entry)
	} else if f.Keys[i].SHA512 == entry.SHA512 {
		status = "unchanged"
	} else if replace {
		status = "replaced"
		f.Keys[i] = entry
	} else {
		return fmt.Errorf("%s is already in the key file with a different secret (--replace overwrites it)", id)
	}
	if status != "unchanged" {
		if err := writeKeyFile(path, f, stderr); err != nil {
			return err
		}
	}
	fmt.Fprintln(stderr, status)
	fmt.Fprintln(stdout, id)
	return nil
}

// oneLine keeps a stored string from breaking, or restyling, a line of output.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// column is a value in `list`, "-" when there is none.
func column(s string) string {
	if s == "" {
		return "-"
	}
	return oneLine(s)
}

func keysList(args []string, _ io.Reader, stdout, _ io.Writer) error {
	fs, file := keysFlags("list")
	if err := parseKeysFlags(fs, file, args, 0); err != nil {
		return err
	}
	f, _, err := readKeyFile(*file)
	if err != nil {
		return err
	}
	sort.Slice(f.Keys, func(i, j int) bool { return f.Keys[i].ID < f.Keys[j].ID })
	for _, e := range f.Keys {
		fmt.Fprintf(stdout, "%s  %s  %s  %s\n", e.ID, column(e.Created), column(e.Source), column(e.Label))
	}
	return nil
}

func keysRevoke(args []string, _ io.Reader, stdout, stderr io.Writer) error {
	fs, file := keysFlags("revoke")
	if err := parseKeysFlags(fs, file, args, 1); err != nil {
		return err
	}
	id := fs.Arg(0)
	if !keyIDPattern.MatchString(id) {
		return errors.New("that is not a key id: give the part before ':', never the whole key")
	}
	f, _, err := readKeyFile(*file)
	if err != nil {
		return err
	}
	i := f.index(id)
	if i < 0 {
		return errors.New("no key has that id (see `keys list`)")
	}
	f.Keys = append(f.Keys[:i], f.Keys[i+1:]...)
	if err := writeKeyFile(*file, f, stderr); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "revoked %s\n", id)
	return nil
}

func keysCheck(args []string, stdin io.Reader, stdout, _ io.Writer) error {
	fs, file := keysFlags("check")
	fromStdin := fs.Bool("stdin", false, "")
	if err := parseKeysFlags(fs, file, args, 0); err != nil {
		return err
	}
	if !*fromStdin {
		return usageError("--stdin is required: a key is never taken from the command line")
	}
	_, store, err := readKeyFile(*file)
	if err != nil {
		return err
	}
	key, err := readStdinKey(stdin)
	if err != nil {
		return err
	}
	if !store.Check(key) {
		fmt.Fprintln(stdout, "no")
		return errNoMatch
	}
	id, _, _ := strings.Cut(key, ":")
	fmt.Fprintf(stdout, "ok %s\n", id)
	return nil
}
