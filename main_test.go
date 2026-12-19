package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- harness ---------------------------------------------------------------

const testKey = "test-client-key"

// seen is what a stub backend received.
type seen struct {
	Path        string
	ContentType string
	Auth        string
	Length      int64
	Body        []byte
}

// stub is a backend that records its last request and answers with handler.
type stub struct {
	*httptest.Server
	mu   sync.Mutex
	last seen
	hits int
}

func newStub(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *stub {
	t.Helper()
	s := &stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.last = seen{
			Path: r.URL.Path, ContentType: r.Header.Get("Content-Type"),
			Auth: r.Header.Get("Authorization"), Length: r.ContentLength, Body: body,
		}
		s.hits++
		s.mu.Unlock()
		handler(w, r, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *stub) request() seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *stub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

// router is serve with a static testKey added when cfg has no static list, for
// the tests that are not about who may get in. Anything about credentials must
// use serve: an added key would hide a router that lets everyone through.
func router(t *testing.T, cfg *Config) *httptest.Server {
	t.Helper()
	if len(cfg.ClientAPIKeys) == 0 {
		cfg.ClientAPIKeys = []string{testKey}
	}
	return serve(t, cfg)
}

// serve starts the real mux against cfg exactly as given, with the globals the
// handlers read pointed at it for the length of the test. Tests here are
// sequential, as the globals require.
func serve(t *testing.T, cfg *Config) *httptest.Server {
	t.Helper()
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:0"
	}
	oldCur, oldClient, oldAudit := current.Load(), httpClient, audit
	current.Store(cfg)
	httpClient = newHTTPClient(cfg)
	audit = nil
	if cfg.Audit != nil {
		a, err := newAuditLog(cfg.Audit)
		if err != nil {
			t.Fatal(err)
		}
		audit = a
	}
	srv := httptest.NewServer(newMux())
	t.Cleanup(func() {
		srv.Close()
		if audit != nil {
			audit.mu.Lock()
			if audit.file != nil {
				audit.file.Close()
			}
			audit.mu.Unlock()
		}
		current.Store(oldCur)
		httpClient, audit = oldClient, oldAudit
	})
	return srv
}

// auditRecords waits for n records (a record is written just after the reply
// is, so the client can be ahead of it) and returns them all.
func auditRecords(t *testing.T, dir string, n int) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for deadline := time.Now().Add(3 * time.Second); ; {
		recs = nil
		files, _ := filepath.Glob(filepath.Join(dir, "audit-*.jsonl"))
		for _, f := range files {
			raw, _ := os.ReadFile(f)
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if line == "" {
					continue
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("audit line is not JSON: %v\n%s", err, line)
				}
				recs = append(recs, rec)
			}
		}
		if len(recs) >= n || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(recs) < n {
		t.Fatalf("want %d audit records, have %d: %v", n, len(recs), recs)
	}
	return recs
}

func lastOutcome(t *testing.T, dir string, n int) string {
	t.Helper()
	recs := auditRecords(t, dir, n)
	return recs[len(recs)-1]["outcome"].(string)
}

type formPart struct {
	name, filename, ctype string
	data                  []byte
}

const testBoundary = "testboundary-8f3a91c2"

func buildMultipart(t *testing.T, boundary string, parts []formPart) (body []byte, ctype string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.SetBoundary(boundary); err != nil {
		t.Fatal(err)
	}
	for _, p := range parts {
		var w io.Writer
		var err error
		if p.filename == "" {
			w, err = mw.CreateFormField(p.name)
		} else {
			h := map[string][]string{
				"Content-Disposition": {`form-data; name="` + p.name + `"; filename="` + p.filename + `"`},
				"Content-Type":        {p.ctype},
			}
			w, err = mw.CreatePart(h)
		}
		if err != nil {
			t.Fatal(err)
		}
		w.Write(p.data)
	}
	mw.Close()
	return buf.Bytes(), "multipart/form-data; boundary=" + boundary
}

// fakeAudio is binary content that is awkward on purpose: CRLFs, dashes, NULs.
func fakeAudio(n int) []byte {
	rnd := rand.New(rand.NewSource(7))
	b := make([]byte, n)
	rnd.Read(b)
	copy(b, "AUDIOMARKER\r\n--not-a-boundary\r\n\x00\x01")
	return b
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// echoBackend answers a transcription upload with what it received.
func echoBackend(t *testing.T) *stub {
	return newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		out := map[string]any{"text": "hello world", "language": "en"}
		_, params, perr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		var err error = perr
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(422)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		fields := map[string]string{}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(p)
			if p.FileName() != "" {
				out["file_sha256"] = sum(data)
				out["file_name"] = p.FileName()
				out["file_type"] = p.Header.Get("Content-Type")
			} else {
				fields[p.FormName()] = string(data)
			}
		}
		out["fields"] = fields
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
}

func transcribeCfg(back *stub) *Config {
	return &Config{Tiers: map[string]Tier{
		"transcribe-great": {BaseURL: back.URL + "/v1", Model: "whisper-backend", Kind: "transcription", APIKey: "backend-secret"},
	}}
}

func post(t *testing.T, url, ctype string, body []byte, auth bool) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+testKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func errMessage(raw []byte) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(raw, &env)
	return env.Error.Message
}

// --- multipart forwarding --------------------------------------------------

func TestMultipartForwarding(t *testing.T) {
	audio := fakeAudio(300 * 1024)
	for _, tc := range []struct {
		name  string
		parts []formPart
	}{
		{"model before file", []formPart{
			{name: "model", data: []byte("transcribe-great")},
			{name: "language", data: []byte("fr")},
			{name: "file", filename: "clip.wav", ctype: "audio/wav", data: audio},
			{name: "prompt", data: []byte("Accents: café")},
		}},
		{"model after file", []formPart{
			{name: "file", filename: "clip.wav", ctype: "audio/wav", data: audio},
			{name: "language", data: []byte("fr")},
			{name: "prompt", data: []byte("Accents: café")},
			{name: "model", data: []byte("transcribe-great")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			back := echoBackend(t)
			srv := router(t, transcribeCfg(back))
			body, ctype := buildMultipart(t, testBoundary, tc.parts)

			resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
			if resp.StatusCode != 200 {
				t.Fatalf("status %d: %s", resp.StatusCode, raw)
			}
			var got struct {
				Text       string            `json:"text"`
				FileSHA256 string            `json:"file_sha256"`
				FileName   string            `json:"file_name"`
				FileType   string            `json:"file_type"`
				Fields     map[string]string `json:"fields"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.FileSHA256 != sum(audio) {
				t.Errorf("file bytes changed: %s != %s", got.FileSHA256, sum(audio))
			}
			if got.FileName != "clip.wav" || got.FileType != "audio/wav" {
				t.Errorf("file metadata changed: %q %q", got.FileName, got.FileType)
			}
			if got.Fields["model"] != "whisper-backend" {
				t.Errorf("model not rewritten: %q", got.Fields["model"])
			}
			if got.Fields["language"] != "fr" || got.Fields["prompt"] != "Accents: café" {
				t.Errorf("other fields changed: %v", got.Fields)
			}
			if len(got.Fields) != 3 {
				t.Errorf("unexpected fields: %v", got.Fields)
			}
			// The reply is passed through, not unleaked or reinterpreted.
			if got.Text != "hello world" {
				t.Errorf("reply altered: %s", raw)
			}

			rq := back.request()
			if rq.Path != "/v1/audio/transcriptions" {
				t.Errorf("backend path %q", rq.Path)
			}
			mt, params, err := mime.ParseMediaType(rq.ContentType)
			if err != nil || mt != "multipart/form-data" || params["boundary"] != testBoundary {
				t.Errorf("boundary not preserved: %q", rq.ContentType)
			}
			if rq.Length != int64(len(rq.Body)) {
				t.Errorf("Content-Length %d, body %d", rq.Length, len(rq.Body))
			}
			if rq.Auth != "Bearer backend-secret" {
				t.Errorf("backend credential not applied: %q", rq.Auth)
			}
		})
	}
}

func TestMultipartUnusableBoundaryFallsBack(t *testing.T) {
	// 71 characters is over the writer's limit, so it cannot be reused.
	boundary := strings.Repeat("b", 71)
	var raw bytes.Buffer
	raw.WriteString("--" + boundary + "\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\ntranscribe-great\r\n")
	raw.WriteString("--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.wav\"\r\n\r\nxyz\r\n")
	raw.WriteString("--" + boundary + "--\r\n")

	back := echoBackend(t)
	srv := router(t, transcribeCfg(back))
	resp, out := post(t, srv.URL+"/v1/audio/transcriptions", "multipart/form-data; boundary="+boundary, raw.Bytes(), true)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	if strings.Contains(back.request().ContentType, boundary) {
		t.Errorf("expected a fresh boundary, got %q", back.request().ContentType)
	}
	if !strings.Contains(string(out), sum([]byte("xyz"))) {
		t.Errorf("file did not arrive intact: %s", out)
	}
}

// --- multipart errors ------------------------------------------------------

func TestMultipartErrors(t *testing.T) {
	audio := fakeAudio(4096)
	file := formPart{name: "file", filename: "a.wav", ctype: "audio/wav", data: audio}

	cases := []struct {
		name    string
		parts   []formPart
		status  int
		outcome string
	}{
		{"missing model", []formPart{file, {name: "language", data: []byte("en")}}, 400, "no_model"},
		{"empty model", []formPart{file, {name: "model", data: nil}}, 400, "no_model"},
		{"duplicate model", []formPart{
			{name: "model", data: []byte("transcribe-great")}, file,
			{name: "model", data: []byte("transcribe-great")}}, 400, "bad_multipart"},
		{"unknown tier", []formPart{file, {name: "model", data: []byte("nope")}}, 404, "unknown_tier"},
		{"model sent as a file does not count", []formPart{
			{name: "model", filename: "m.txt", ctype: "text/plain", data: []byte("transcribe-great")}}, 400, "no_model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			back := echoBackend(t)
			cfg := transcribeCfg(back)
			cfg.Audit = &Audit{Dir: t.TempDir()}
			srv := router(t, cfg)
			body, ctype := buildMultipart(t, testBoundary, tc.parts)
			resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.status, raw)
			}
			if errMessage(raw) == "" {
				t.Errorf("no OpenAI error envelope: %s", raw)
			}
			if got := lastOutcome(t, cfg.Audit.Dir, 1); got != tc.outcome {
				t.Errorf("outcome %q, want %q", got, tc.outcome)
			}
			if back.count() != 0 {
				t.Errorf("a refused request reached the backend")
			}
		})
	}

	t.Run("unparseable body", func(t *testing.T) {
		back := echoBackend(t)
		cfg := transcribeCfg(back)
		cfg.Audit = &Audit{Dir: t.TempDir()}
		srv := router(t, cfg)
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions",
			"multipart/form-data; boundary=zzz", []byte("this is not multipart"), true)
		if resp.StatusCode != 400 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		// Not "no_model": a body that cannot be read is not a missing field.
		if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "bad_multipart" {
			t.Errorf("outcome %q", got)
		}
	})

	t.Run("truncated body", func(t *testing.T) {
		back := echoBackend(t)
		cfg := transcribeCfg(back)
		cfg.Audit = &Audit{Dir: t.TempDir()}
		srv := router(t, cfg)
		body, ctype := buildMultipart(t, testBoundary, []formPart{
			{name: "model", data: []byte("transcribe-great")}, file})
		// Cut the closing boundary and part of the file off.
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body[:len(body)-2000], true)
		if resp.StatusCode != 400 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "bad_multipart" {
			t.Errorf("outcome %q", got)
		}
	})

	t.Run("over the cap", func(t *testing.T) {
		back := echoBackend(t)
		cfg := transcribeCfg(back)
		cfg.MaxUploadBytes = 2048
		cfg.Audit = &Audit{Dir: t.TempDir()}
		srv := router(t, cfg)
		body, ctype := buildMultipart(t, testBoundary, []formPart{
			{name: "model", data: []byte("transcribe-great")}, file})
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "too_large" {
			t.Errorf("outcome %q", got)
		}
		if back.count() != 0 {
			t.Errorf("an oversized upload reached the backend")
		}
	})

	t.Run("the cap is multipart only", func(t *testing.T) {
		back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"model":"chat-backend","ok":true}`)
		})
		cfg := &Config{MaxUploadBytes: 1024, Tiers: map[string]Tier{
			"great": {BaseURL: back.URL + "/v1", Model: "chat-backend"}}}
		srv := router(t, cfg)
		big := `{"model":"great","messages":[{"role":"user","content":"` + strings.Repeat("x", 8192) + `"}]}`
		resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json", []byte(big), true)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
	})

	t.Run("json body to a transcription tier", func(t *testing.T) {
		back := echoBackend(t)
		cfg := transcribeCfg(back)
		cfg.Audit = &Audit{Dir: t.TempDir()}
		srv := router(t, cfg)
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", "application/json",
			[]byte(`{"model":"transcribe-great"}`), true)
		if resp.StatusCode != 400 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		if !strings.Contains(errMessage(raw), "multipart/form-data") {
			t.Errorf("message does not say what is needed: %q", errMessage(raw))
		}
		if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "bad_multipart" {
			t.Errorf("outcome %q", got)
		}
		if back.count() != 0 {
			t.Errorf("request reached the backend")
		}
	})
}

// --- kinds -----------------------------------------------------------------

func TestKindMismatches(t *testing.T) {
	back := echoBackend(t)
	chat := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"chat-backend"}`)
	})
	cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
		"transcribe-great": {BaseURL: back.URL + "/v1", Model: "whisper-backend", Kind: "transcription"},
		"great":            {BaseURL: chat.URL + "/v1", Model: "chat-backend"},
		"explicit":         {BaseURL: chat.URL + "/v1", Model: "chat-backend", Kind: "chat"},
	}}
	srv := router(t, cfg)

	mp, mpType := buildMultipart(t, testBoundary, []formPart{
		{name: "model", data: []byte("transcribe-great")},
		{name: "file", filename: "a.wav", ctype: "audio/wav", data: fakeAudio(100)}})
	mpChat, mpChatType := buildMultipart(t, testBoundary, []formPart{
		{name: "model", data: []byte("great")},
		{name: "file", filename: "a.wav", ctype: "audio/wav", data: fakeAudio(100)}})

	cases := []struct {
		name, path, ctype string
		body              []byte
		wantInMsg         string
	}{
		{"transcription tier at chat completions", "/v1/chat/completions", "application/json",
			[]byte(`{"model":"transcribe-great","messages":[]}`), "/v1/audio/transcriptions"},
		{"transcription tier at chat completions, multipart", "/v1/chat/completions", mpType, mp,
			"/v1/audio/transcriptions"},
		{"transcription tier at another audio path", "/v1/audio/translations", mpType, mp,
			"/v1/audio/transcriptions"},
		{"chat tier at the audio path, json", "/v1/audio/transcriptions", "application/json",
			[]byte(`{"model":"great"}`), `"great"`},
		{"chat tier at the audio path, multipart", "/v1/audio/transcriptions", mpChatType, mpChat, `"great"`},
		{"chat tier at another audio path", "/v1/audio/speech", "application/json",
			[]byte(`{"model":"great"}`), `"great"`},
		{"multipart body to a chat tier", "/v1/chat/completions", mpChatType, mpChat, `"great"`},
		{"explicit chat kind behaves like the default", "/v1/audio/transcriptions", "application/json",
			[]byte(`{"model":"explicit"}`), `"explicit"`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := post(t, srv.URL+tc.path, tc.ctype, tc.body, true)
			if resp.StatusCode != 400 {
				t.Fatalf("status %d: %s", resp.StatusCode, raw)
			}
			if !strings.Contains(errMessage(raw), tc.wantInMsg) {
				t.Errorf("message %q does not mention %q", errMessage(raw), tc.wantInMsg)
			}
			if got := lastOutcome(t, cfg.Audit.Dir, i+1); got != "wrong_endpoint" {
				t.Errorf("outcome %q", got)
			}
		})
	}
	if back.count() != 0 || chat.count() != 0 {
		t.Errorf("a refused request reached a backend (%d, %d)", back.count(), chat.count())
	}
}

func TestInvalidKindFailsToLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "tiers.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// These configs are about tiers, so they run open. Each refusal is checked
	// by its reason: a config is also refused for naming no credential.
	const head = `{"listen":"127.0.0.1:1","allow_unauthenticated":true,`
	if _, err := loadConfig(write(head + `"tiers":{"x":{"base_url":"http://127.0.0.1:2/v1","model":"m","kind":"speech"}}}`)); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Errorf("kind \"speech\" should be rejected for its kind: %v", err)
	}
	for _, kind := range []string{"", `,"kind":"chat"`, `,"kind":"transcription"`} {
		c, err := loadConfig(write(head + `"tiers":{"x":{"base_url":"http://127.0.0.1:2/v1","model":"m"` + kind + `}}}`))
		if err != nil {
			t.Errorf("kind %q should load: %v", kind, err)
			continue
		}
		if want := strings.Contains(kind, "transcription"); c.Tiers["x"].transcription() != want {
			t.Errorf("kind %q: transcription()=%v", kind, !want)
		}
	}
	if _, err := loadConfig(write(head + `"max_upload_bytes":-1,"tiers":{"x":{"base_url":"http://127.0.0.1:2/v1","model":"m"}}}`)); err == nil || !strings.Contains(err.Error(), "max_upload_bytes") {
		t.Errorf("negative max_upload_bytes should be rejected for itself: %v", err)
	}
	c, err := loadConfig(write(head + `"tiers":{"x":{"base_url":"http://127.0.0.1:2/v1","model":"m"}}}`))
	if err != nil || c.maxUpload() != 32<<20 {
		t.Errorf("default upload cap: %v %v", c, err)
	}
}

func TestTiersAndModelsListing(t *testing.T) {
	cfg := &Config{Tiers: map[string]Tier{
		"transcribe-great": {BaseURL: "http://127.0.0.1:1/v1", Model: "w", Kind: "transcription"},
		"great":            {BaseURL: "http://127.0.0.1:1/v1", Model: "g"},
	}}
	srv := router(t, cfg)

	get := func(path string) []byte {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return raw
	}
	var tiers struct {
		Tiers map[string]map[string]any `json:"tiers"`
	}
	json.Unmarshal(get("/_tiers"), &tiers)
	if tiers.Tiers["transcribe-great"]["kind"] != "transcription" || tiers.Tiers["great"]["kind"] != "chat" {
		t.Errorf("/_tiers kinds: %v", tiers.Tiers)
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal(get("/v1/models"), &models)
	if len(models.Data) != 2 {
		t.Errorf("/v1/models should list every tier: %v", models.Data)
	}
	if d := describe(cfg); !strings.Contains(d, "transcribe-great -> http://127.0.0.1:1/v1 [w] (transcription)") ||
		strings.Contains(d, "[g] (") {
		t.Errorf("describe: %s", d)
	}
}

// --- LM Studio's native model list -----------------------------------------

// lmstudioModel is the part of an /api/v1/models entry that LM Studio clients
// read: OpenClaw keeps `type: "llm"` entries by `key`, and skips its load call
// when a loaded instance's context_length covers what it wants.
type lmstudioModel struct {
	Type             string `json:"type"`
	Publisher        string `json:"publisher"`
	Key              string `json:"key"`
	DisplayName      string `json:"display_name"`
	MaxContextLength *int   `json:"max_context_length"`
	LoadedInstances  []struct {
		ID     string `json:"id"`
		Config *struct {
			ContextLength int `json:"context_length"`
		} `json:"config"`
	} `json:"loaded_instances"`
}

func TestLMStudioModelsListing(t *testing.T) {
	cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
		"transcribe-great": {BaseURL: "http://127.0.0.1:1/v1", Model: "w", Kind: "transcription"},
		"instant":          {BaseURL: "http://127.0.0.1:1/v1", Model: "i", ContextLength: 262144},
		"amazing":          {BaseURL: "http://127.0.0.1:1/v1", Model: "a", ContextLength: 524288},
		"great":            {BaseURL: "http://127.0.0.1:1/v1", Model: "g"},
	}}
	srv := router(t, cfg)

	get := func(path string, auth bool) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if auth {
			req.Header.Set("Authorization", "Bearer "+testKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	resp, raw := get("/api/v1/models", false)
	if resp.StatusCode != 401 {
		t.Errorf("without a key: status %d: %s", resp.StatusCode, raw)
	}
	if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "denied" {
		t.Errorf("denied request audited as %q", got)
	}

	resp, raw = get("/api/v1/models", true)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("status %d, type %q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	}
	if got := lastOutcome(t, cfg.Audit.Dir, 2); got != "ok" {
		t.Errorf("listing audited as %q", got)
	}
	var list struct {
		Models []lmstudioModel `json:"models"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	keys := []string{}
	for _, m := range list.Models {
		keys = append(keys, m.Key)
	}
	// Chat tiers only, sorted. The transcription tier has no LM Studio type.
	if strings.Join(keys, ",") != "amazing,great,instant" {
		t.Fatalf("keys %v", keys)
	}
	for _, m := range list.Models {
		if m.Type != "llm" || m.DisplayName != m.Key || m.Publisher != "llm-router" {
			t.Errorf("%s: type %q display %q publisher %q", m.Key, m.Type, m.DisplayName, m.Publisher)
		}
		if len(m.LoadedInstances) != 1 || m.LoadedInstances[0].ID != m.Key {
			t.Errorf("%s: loaded_instances %+v", m.Key, m.LoadedInstances)
		}
	}
	for i, want := range []int{524288, 0, 262144} {
		m := list.Models[i]
		if want == 0 {
			// No configured window: nothing is claimed, not even a guess.
			if m.MaxContextLength != nil || m.LoadedInstances[0].Config != nil {
				t.Errorf("%s: advertised a window it was never given: %s", m.Key, raw)
			}
			continue
		}
		if m.MaxContextLength == nil || *m.MaxContextLength != want ||
			m.LoadedInstances[0].Config == nil || m.LoadedInstances[0].Config.ContextLength != want {
			t.Errorf("%s: want context %d: %s", m.Key, want, raw)
		}
	}
	// The backend's own model names never reach the client.
	for _, leak := range []string{`"a"`, `"g"`, `"i"`, `"w"`, "127.0.0.1"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("listing leaks %s: %s", leak, raw)
		}
	}

	var tiers struct {
		Tiers map[string]map[string]any `json:"tiers"`
	}
	_, raw = get("/_tiers", true)
	json.Unmarshal(raw, &tiers)
	if tiers.Tiers["amazing"]["context_length"] != float64(524288) {
		t.Errorf("/_tiers context_length: %v", tiers.Tiers["amazing"])
	}
	if _, ok := tiers.Tiers["great"]["context_length"]; ok {
		t.Errorf("/_tiers shows a context_length that was never set: %v", tiers.Tiers["great"])
	}
	if d := describe(cfg); !strings.Contains(d, "amazing -> http://127.0.0.1:1/v1 [a] (context 524288)") ||
		strings.Contains(d, "[g] (") {
		t.Errorf("describe: %s", d)
	}
}

func TestContextLengthValidation(t *testing.T) {
	dir := t.TempDir()
	load := func(tier string) (*Config, error) {
		p := filepath.Join(dir, "tiers.json")
		body := `{"listen":"127.0.0.1:1","allow_unauthenticated":true,"tiers":{"x":{"base_url":"http://127.0.0.1:2/v1","model":"m"` + tier + `}}}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(p)
	}
	if c, err := load(`,"context_length":131072`); err != nil || c.Tiers["x"].ContextLength != 131072 {
		t.Errorf("chat context_length should load: %v %v", c, err)
	}
	if _, err := load(`,"context_length":-1`); err == nil || !strings.Contains(err.Error(), "context_length") {
		t.Errorf("a negative context_length should be rejected for itself: %v", err)
	}
	if _, err := load(`,"kind":"transcription","context_length":4096`); err == nil || !strings.Contains(err.Error(), "context_length") {
		t.Errorf("context_length on a transcription tier should be rejected for itself: %v", err)
	}
}

// --- response_format -------------------------------------------------------

func uploadWith(t *testing.T, extra ...formPart) ([]byte, string) {
	parts := []formPart{
		{name: "model", data: []byte("transcribe-great")},
		{name: "file", filename: "a.wav", ctype: "audio/wav", data: fakeAudio(2048)},
	}
	return buildMultipart(t, testBoundary, append(parts, extra...))
}

func TestResponseFormat(t *testing.T) {
	jsonBackend := func(t *testing.T, status int, ctype, reply string) *stub {
		return newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			io.WriteString(w, reply)
		})
	}
	const transcript = "Hello, café.\nSecond line."

	t.Run("text becomes text/plain", func(t *testing.T) {
		reply, _ := json.Marshal(map[string]any{"text": transcript, "language": "en"})
		back := jsonBackend(t, 200, "application/json", string(reply))
		srv := router(t, transcribeCfg(back))
		body, ctype := uploadWith(t, formPart{name: "response_format", data: []byte("text")})
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
			t.Errorf("Content-Type %q", got)
		}
		if string(raw) != transcript {
			t.Errorf("body %q", raw)
		}
		if resp.ContentLength != int64(len(transcript)) {
			t.Errorf("Content-Length %d, want %d", resp.ContentLength, len(transcript))
		}
		// The backend was asked for JSON, which is all it can produce.
		mr := multipart.NewReader(bytes.NewReader(back.request().Body), testBoundary)
		for {
			p, err := mr.NextPart()
			if err != nil {
				t.Fatal("response_format part missing in forwarded body")
			}
			if p.FormName() == "response_format" {
				v, _ := io.ReadAll(p)
				if string(v) != "json" {
					t.Errorf("backend got response_format %q", v)
				}
				break
			}
		}
	})

	t.Run("json and absent pass through", func(t *testing.T) {
		const reply = `{"text":"hi","language":"en"}`
		back := jsonBackend(t, 200, "application/json", reply)
		srv := router(t, transcribeCfg(back))
		for _, extra := range [][]formPart{nil, {{name: "response_format", data: []byte("json")}}, {{name: "response_format", data: nil}}} {
			body, ctype := uploadWith(t, extra...)
			resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
			if resp.StatusCode != 200 || string(raw) != reply ||
				!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
				t.Errorf("not passed through: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
			}
		}
	})

	t.Run("unsupported formats are refused", func(t *testing.T) {
		back := jsonBackend(t, 200, "application/json", `{"text":"hi"}`)
		cfg := transcribeCfg(back)
		cfg.Audit = &Audit{Dir: t.TempDir()}
		srv := router(t, cfg)
		for i, f := range []string{"srt", "vtt", "verbose_json", "diarized_json", "bogus", "TEXT"} {
			body, ctype := uploadWith(t, formPart{name: "response_format", data: []byte(f)})
			resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
			if resp.StatusCode != 400 {
				t.Errorf("%s: status %d", f, resp.StatusCode)
				continue
			}
			if m := errMessage(raw); !strings.Contains(m, "json") || !strings.Contains(m, "text") {
				t.Errorf("%s: message should list json and text: %q", f, m)
			}
			if got := lastOutcome(t, cfg.Audit.Dir, i+1); got != "unsupported_format" {
				t.Errorf("%s: outcome %q", f, got)
			}
		}
		if back.count() != 0 {
			t.Errorf("refused formats reached the backend")
		}
	})

	t.Run("text with a backend error passes through", func(t *testing.T) {
		const reply = `{"error":{"message":"boom","type":"server_error"}}`
		back := jsonBackend(t, 500, "application/json", reply)
		srv := router(t, transcribeCfg(back))
		body, ctype := uploadWith(t, formPart{name: "response_format", data: []byte("text")})
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
		if resp.StatusCode != 500 || string(raw) != reply ||
			!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			t.Errorf("error not passed through: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
		}
	})

	t.Run("text with an unparseable or textless reply passes through", func(t *testing.T) {
		for _, reply := range []string{`not json`, `{"language":"en"}`, `{"text":42}`, `{"text":null}`, `[]`} {
			back := jsonBackend(t, 200, "application/json", reply)
			srv := router(t, transcribeCfg(back))
			body, ctype := uploadWith(t, formPart{name: "response_format", data: []byte("text")})
			resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
			if resp.StatusCode != 200 || string(raw) != reply ||
				!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
				t.Errorf("%q not passed through: %d %q %q", reply, resp.StatusCode, resp.Header.Get("Content-Type"), raw)
			}
		}
	})

	t.Run("empty text is still text", func(t *testing.T) {
		back := jsonBackend(t, 200, "application/json", `{"text":""}`)
		srv := router(t, transcribeCfg(back))
		body, ctype := uploadWith(t, formPart{name: "response_format", data: []byte("text")})
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
		if resp.StatusCode != 200 || len(raw) != 0 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
			t.Errorf("%d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
		}
	})

	t.Run("text with stream=true passes the stream through", func(t *testing.T) {
		const events = "data: {\"type\":\"transcript.text.delta\",\"delta\":\"hi\"}\n\n" +
			"data: {\"type\":\"transcript.text.done\",\"text\":\"hi\"}\n\n"
		back := jsonBackend(t, 200, "text/event-stream", events)
		srv := router(t, transcribeCfg(back))
		body, ctype := uploadWith(t,
			formPart{name: "response_format", data: []byte("text")},
			formPart{name: "stream", data: []byte("true")})
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
		if resp.StatusCode != 200 || string(raw) != events ||
			!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Errorf("%d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
		}
	})
}

// --- streaming -------------------------------------------------------------

func TestTranscriptionStreamIsNotHeldBack(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"transcript.text.delta\",\"delta\":\"Hel\"}\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "data: {\"type\":\"transcript.text.done\",\"text\":\"Hello\"}\n\n")
	})
	// The substitution guard is on (the default) and the tier's backend name
	// differs from its tier name: both would act on a chat tier.
	srv := router(t, transcribeCfg(back))
	body, ctype := uploadWith(t, formPart{name: "stream", data: []byte("true")})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/transcriptions", bytes.NewReader(body))
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}

	first := make(chan string, 1)
	br := bufio.NewReader(resp.Body)
	go func() {
		line, _ := br.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if !strings.Contains(line, "transcript.text.delta") {
			t.Errorf("first event: %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event did not arrive while the backend was still streaming")
	}
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "transcript.text.done") {
		t.Errorf("rest of stream: %q", rest)
	}
}

// --- audit -----------------------------------------------------------------

func TestAuditMultipart(t *testing.T) {
	audio := fakeAudio(64 * 1024)
	run := func(t *testing.T, a *Audit) (rec map[string]any, line string) {
		back := echoBackend(t)
		cfg := transcribeCfg(back)
		cfg.Audit = a
		srv := router(t, cfg)
		body, ctype := buildMultipart(t, testBoundary, []formPart{
			{name: "file", filename: "clip.wav", ctype: "audio/wav", data: audio},
			{name: "model", data: []byte("transcribe-great")},
			{name: "language", data: []byte("fr")},
			{name: "prompt", data: []byte(strings.Repeat("p", 500))},
		})
		resp, raw := post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		recs := auditRecords(t, a.Dir, 1)
		files, _ := filepath.Glob(filepath.Join(a.Dir, "audit-*.jsonl"))
		data, _ := os.ReadFile(files[0])
		return recs[0], string(data)
	}

	t.Run("bodies on", func(t *testing.T) {
		max := 100
		rec, line := run(t, &Audit{Dir: t.TempDir(), MaxBodyBytes: max})
		if rec["outcome"] != "ok" || rec["tier"] != "transcribe-great" {
			t.Errorf("record: %v", rec)
		}
		files, _ := rec["files"].([]any)
		if len(files) != 1 {
			t.Fatalf("files: %v", rec["files"])
		}
		f := files[0].(map[string]any)
		if f["field"] != "file" || f["filename"] != "clip.wav" || f["content_type"] != "audio/wav" ||
			f["bytes"] != float64(len(audio)) || f["sha256"] != sum(audio) {
			t.Errorf("file metadata: %v", f)
		}
		req, _ := rec["request"].(map[string]any)
		if req["model"] != "transcribe-great" || req["language"] != "fr" {
			t.Errorf("request fields: %v", req)
		}
		if p, _ := req["prompt"].(string); len(p) != max {
			t.Errorf("prompt should be cut to %d bytes, is %d", max, len(p))
		}
		if _, ok := req["file"]; ok {
			t.Errorf("file part leaked into request: %v", req)
		}
		if rec["req_bytes"] == nil {
			t.Error("req_bytes missing")
		}
		if strings.Contains(line, "AUDIOMARKER") || len(line) > 4096 {
			t.Errorf("audio content reached the log (%d bytes)", len(line))
		}
	})

	t.Run("bodies off still records files", func(t *testing.T) {
		off := false
		rec, _ := run(t, &Audit{Dir: t.TempDir(), LogBodies: &off})
		if _, ok := rec["request"]; ok {
			t.Errorf("request recorded with log_bodies=false: %v", rec["request"])
		}
		if files, _ := rec["files"].([]any); len(files) != 1 {
			t.Errorf("files: %v", rec["files"])
		}
	})
}

func TestAuditKeepsNonJSONBodies(t *testing.T) {
	back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {})
	cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
		"great": {BaseURL: back.URL + "/v1", Model: "g"}}}
	srv := router(t, cfg)

	// Small, so it is under max_body_bytes and used to be stored as RawMessage,
	// which made the whole record fail to marshal and vanish.
	resp, _ := post(t, srv.URL+"/v1/chat/completions", "text/plain", []byte("this is not json {"), true)
	if resp.StatusCode != 400 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	rec := auditRecords(t, cfg.Audit.Dir, 1)[0]
	if rec["outcome"] != "bad_json" || rec["request"] != "this is not json {" {
		t.Errorf("record: %v", rec)
	}

	// Valid JSON is still stored structured, not as an escaped string.
	post(t, srv.URL+"/v1/chat/completions", "application/json", []byte(`{"model":"nope","x":[1,2]}`), true)
	rec = auditRecords(t, cfg.Audit.Dir, 2)[1]
	if _, ok := rec["request"].(map[string]any); !ok {
		t.Errorf("JSON body should stay structured: %#v", rec["request"])
	}

	// Truncation still applies, with its marker.
	cfg.Audit.MaxBodyBytes = 8
	post(t, srv.URL+"/v1/chat/completions", "text/plain", []byte("0123456789abcdef"), true)
	rec = auditRecords(t, cfg.Audit.Dir, 3)[2]
	if rec["request"] != "01234567" || rec["request_truncated"] != true {
		t.Errorf("truncation: %v", rec)
	}
}

// --- chat regression -------------------------------------------------------

func TestChatRewriteAndUnleak(t *testing.T) {
	back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"1","model":"backend-model","system_fingerprint":"backend-model",`+
			`"choices":[{"message":{"content":"I am backend-model"}}]}`)
	})
	srv := router(t, &Config{Tiers: map[string]Tier{
		"fast": {BaseURL: back.URL + "/v1", Model: "backend-model"}}})

	resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json",
		[]byte(`{"model":"fast","temperature":0.10,"messages":[{"role":"user","content":"hi"}]}`), true)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	rq := back.request()
	if rq.Path != "/v1/chat/completions" || rq.ContentType != "application/json" {
		t.Errorf("backend saw %q %q", rq.Path, rq.ContentType)
	}
	var sent map[string]json.RawMessage
	json.Unmarshal(rq.Body, &sent)
	if string(sent["model"]) != `"backend-model"` || string(sent["temperature"]) != "0.10" {
		t.Errorf("request not rewritten as expected: %s", rq.Body)
	}
	if rq.Length != int64(len(rq.Body)) {
		t.Errorf("Content-Length %d, body %d", rq.Length, len(rq.Body))
	}

	var got struct {
		Model             string `json:"model"`
		SystemFingerprint string `json:"system_fingerprint"`
		Choices           []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	json.Unmarshal(raw, &got)
	if got.Model != "fast" || got.SystemFingerprint != "fast" {
		t.Errorf("backend name leaked: %s", raw)
	}
	// Metadata only: generated text is never altered.
	if got.Choices[0].Message.Content != "I am backend-model" {
		t.Errorf("content altered: %s", raw)
	}
	if resp.ContentLength != int64(len(raw)) {
		t.Errorf("Content-Length %d, body %d", resp.ContentLength, len(raw))
	}
}

func TestChatStreamUnleak(t *testing.T) {
	back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"keepalive\",\"created\":0}\n\n")
		io.WriteString(w, "data: {\"model\":\"backend-model\",\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	})
	srv := router(t, &Config{Tiers: map[string]Tier{
		"fast": {BaseURL: back.URL + "/v1", Model: "backend-model"}}})
	resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json",
		[]byte(`{"model":"fast","stream":true}`), true)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), "backend-model") || strings.Contains(string(raw), "keepalive") {
		t.Errorf("stream leaked a backend name: %s", raw)
	}
	if !strings.Contains(string(raw), `"model":"fast"`) || !strings.Contains(string(raw), "data: [DONE]") {
		t.Errorf("stream: %s", raw)
	}
}

func TestChatModelSubstituted(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"model":"some-other-model"}`)
		})
		cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
			"fast": {BaseURL: back.URL + "/v1", Model: "backend-model"}}}
		srv := router(t, cfg)
		resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json", []byte(`{"model":"fast"}`), true)
		if resp.StatusCode != 502 || !strings.Contains(errMessage(raw), "some-other-model") {
			t.Errorf("%d %s", resp.StatusCode, raw)
		}
		if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "model_substituted" {
			t.Errorf("outcome %q", got)
		}
	})
	t.Run("stream", func(t *testing.T) {
		back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"model\":\"keepalive\"}\n\n")
			io.WriteString(w, "data: {\"model\":\"some-other-model\"}\n\n")
		})
		cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
			"fast": {BaseURL: back.URL + "/v1", Model: "backend-model"}}}
		srv := router(t, cfg)
		resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json",
			[]byte(`{"model":"fast","stream":true}`), true)
		if resp.StatusCode != 502 || strings.Contains(string(raw), "data:") {
			t.Errorf("%d %s", resp.StatusCode, raw)
		}
		if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "model_substituted" {
			t.Errorf("outcome %q", got)
		}
	})
	t.Run("guard off", func(t *testing.T) {
		back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"model":"some-other-model"}`)
		})
		off := false
		srv := router(t, &Config{VerifyResponseModel: &off, Tiers: map[string]Tier{
			"fast": {BaseURL: back.URL + "/v1", Model: "backend-model"}}})
		resp, _ := post(t, srv.URL+"/v1/chat/completions", "application/json", []byte(`{"model":"fast"}`), true)
		if resp.StatusCode != 200 {
			t.Errorf("status %d", resp.StatusCode)
		}
	})
}

func TestAuthRequired(t *testing.T) {
	back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {})
	cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
		"fast": {BaseURL: back.URL + "/v1", Model: "m"}}}
	srv := router(t, cfg)
	resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json", []byte(`{"model":"fast"}`), false)
	if resp.StatusCode != 401 {
		t.Errorf("status %d: %s", resp.StatusCode, raw)
	}
	if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "denied" {
		t.Errorf("outcome %q", got)
	}
	// An upload is refused before its body matters.
	body, ctype := uploadWith(t)
	resp, _ = post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, false)
	if resp.StatusCode != 401 {
		t.Errorf("multipart without a key: status %d", resp.StatusCode)
	}
	if back.count() != 0 {
		t.Errorf("unauthenticated request reached the backend")
	}
}

func TestBackendUnreachable(t *testing.T) {
	// Grab a port, then close it so nothing listens there.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String() + "/v1"
	l.Close()

	cfg := &Config{Audit: &Audit{Dir: t.TempDir()}, Tiers: map[string]Tier{
		"fast":             {BaseURL: dead, Model: "m"},
		"transcribe-great": {BaseURL: dead, Model: "w", Kind: "transcription"},
	}}
	srv := router(t, cfg)

	resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json", []byte(`{"model":"fast"}`), true)
	if resp.StatusCode != 502 || !strings.Contains(errMessage(raw), `"fast"`) {
		t.Errorf("%d %s", resp.StatusCode, raw)
	}
	if got := lastOutcome(t, cfg.Audit.Dir, 1); got != "backend_unreachable" {
		t.Errorf("outcome %q", got)
	}

	body, ctype := uploadWith(t)
	resp, raw = post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
	if resp.StatusCode != 502 || !strings.Contains(errMessage(raw), `"transcribe-great"`) {
		t.Errorf("%d %s", resp.StatusCode, raw)
	}
	if got := lastOutcome(t, cfg.Audit.Dir, 2); got != "backend_unreachable" {
		t.Errorf("outcome %q", got)
	}
}

// --- per-tier log_bodies ---------------------------------------------------

func boolp(b bool) *bool { return &b }

// tierBodiesRun sends one transcription or chat request through a router whose
// audit has the given global settings, and returns the single audit record.
func tierBodiesRun(t *testing.T, transcribe bool, tierSwitch *bool, global *bool, responses bool) map[string]any {
	t.Helper()
	dir := t.TempDir()
	var cfg *Config
	var path, ctype string
	var body []byte
	if transcribe {
		cfg = transcribeCfg(echoBackend(t))
		t0 := cfg.Tiers["transcribe-great"]
		t0.LogBodies = tierSwitch
		cfg.Tiers["transcribe-great"] = t0
		body, ctype = buildMultipart(t, testBoundary, []formPart{
			{name: "file", filename: "clip.wav", ctype: "audio/wav", data: fakeAudio(4096)},
			{name: "model", data: []byte("transcribe-great")},
			{name: "prompt", data: []byte("PRIORTRANSCRIPT")},
		})
		path = "/v1/audio/transcriptions"
	} else {
		back := newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"model":"g","choices":[{"message":{"content":"REPLYMARKER"}}]}`))
		})
		cfg = &Config{Tiers: map[string]Tier{
			"great": {BaseURL: back.URL + "/v1", Model: "g", LogBodies: tierSwitch}}}
		body = []byte(`{"model":"great","messages":[{"role":"user","content":"PROMPTMARKER"}]}`)
		path, ctype = "/v1/chat/completions", "application/json"
	}
	cfg.Audit = &Audit{Dir: dir, LogBodies: global, LogResponses: responses}
	srv := router(t, cfg)
	if resp, raw := post(t, srv.URL+path, ctype, body, true); resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	return auditRecords(t, dir, 1)[0]
}

func TestTierLogBodiesFalseTranscription(t *testing.T) {
	rec := tierBodiesRun(t, true, boolp(false), boolp(true), true)
	if _, ok := rec["request"]; ok {
		t.Errorf("request recorded: %v", rec["request"])
	}
	if _, ok := rec["response"]; ok {
		t.Errorf("response recorded: %v", rec["response"])
	}
	files, _ := rec["files"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["sha256"] != sum(fakeAudio(4096)) {
		t.Errorf("files: %v", rec["files"])
	}
	if rec["tier"] != "transcribe-great" || rec["outcome"] != "ok" || rec["req_bytes"] == nil {
		t.Errorf("record: %v", rec)
	}
}

func TestTierLogBodiesFalseChat(t *testing.T) {
	rec := tierBodiesRun(t, false, boolp(false), boolp(true), true)
	if _, ok := rec["request"]; ok {
		t.Errorf("request recorded: %v", rec["request"])
	}
	if _, ok := rec["request_truncated"]; ok {
		t.Errorf("request_truncated recorded")
	}
	if _, ok := rec["response"]; ok {
		t.Errorf("response recorded: %v", rec["response"])
	}
	if rec["tier"] != "great" || rec["outcome"] != "ok" {
		t.Errorf("record: %v", rec)
	}
}

func TestTierLogBodiesTrueOverridesGlobalOff(t *testing.T) {
	rec := tierBodiesRun(t, false, boolp(true), boolp(false), true)
	req, _ := rec["request"].(map[string]any)
	if req["model"] != "great" {
		t.Errorf("chat request not recorded: %v", rec["request"])
	}
	if r, _ := rec["response"].(string); !strings.Contains(r, "REPLYMARKER") {
		t.Errorf("log_responses should still govern responses: %v", rec["response"])
	}
	rec = tierBodiesRun(t, false, boolp(true), boolp(false), false)
	if _, ok := rec["response"]; ok {
		t.Errorf("true must not force response capture: %v", rec["response"])
	}
	rec = tierBodiesRun(t, true, boolp(true), boolp(false), false)
	req, _ = rec["request"].(map[string]any)
	if req["prompt"] != "PRIORTRANSCRIPT" {
		t.Errorf("transcription request not recorded: %v", rec["request"])
	}
	if files, _ := rec["files"].([]any); len(files) != 1 {
		t.Errorf("files: %v", rec["files"])
	}
}

func TestTierWithoutLogBodiesFollowsGlobal(t *testing.T) {
	for _, transcribe := range []bool{false, true} {
		on := tierBodiesRun(t, transcribe, nil, boolp(true), true)
		if on["request"] == nil || on["response"] == nil {
			t.Errorf("transcribe=%v global on: %v", transcribe, on)
		}
		off := tierBodiesRun(t, transcribe, nil, boolp(false), true)
		if _, ok := off["request"]; ok {
			t.Errorf("transcribe=%v global off recorded request: %v", transcribe, off["request"])
		}
		if off["response"] == nil {
			t.Errorf("transcribe=%v log_responses should still record: %v", transcribe, off)
		}
	}
}

func TestTierLogBodiesEarlyRejectionFollowsGlobal(t *testing.T) {
	for _, global := range []bool{true, false} {
		dir := t.TempDir()
		cfg := &Config{Audit: &Audit{Dir: dir, LogBodies: boolp(global)}, Tiers: map[string]Tier{
			"great": {BaseURL: "http://127.0.0.1:1/v1", Model: "g", LogBodies: boolp(false)}}}
		srv := router(t, cfg)
		resp, _ := post(t, srv.URL+"/v1/chat/completions", "application/json",
			[]byte(`{"model":"nope","x":"EARLY"}`), true)
		if resp.StatusCode != 404 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		rec := auditRecords(t, dir, 1)[0]
		if rec["outcome"] != "unknown_tier" {
			t.Errorf("record: %v", rec)
		}
		if _, has := rec["request"]; has != global {
			t.Errorf("global=%v but request present=%v", global, has)
		}
	}
}

func TestTierLogBodiesVisibility(t *testing.T) {
	cfg := &Config{Tiers: map[string]Tier{
		"transcribe-great": {BaseURL: "http://127.0.0.1:1/v1", Model: "w", Kind: "transcription", LogBodies: boolp(false)},
		"great":            {BaseURL: "http://127.0.0.1:1/v1", Model: "g"},
		"fast":             {BaseURL: "http://127.0.0.1:1/v1", Model: "f", LogBodies: boolp(true)},
	}}
	cfg.Audit = &Audit{Dir: t.TempDir(), LogBodies: boolp(false)}
	srv := router(t, cfg)
	tiersOf := func(url string) map[string]map[string]any {
		req, _ := http.NewRequest(http.MethodGet, url+"/_tiers", nil)
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Tiers map[string]map[string]any `json:"tiers"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		return out.Tiers
	}
	tiers := tiersOf(srv.URL)
	if tiers["transcribe-great"]["log_bodies"] != false ||
		tiers["great"]["log_bodies"] != false ||
		tiers["fast"]["log_bodies"] != true {
		t.Errorf("/_tiers: %v", tiers)
	}
	d := describe(cfg)
	if !strings.Contains(d, "[w] (transcription) (bodies not logged)") ||
		strings.Contains(d, "[g] (") || strings.Contains(d, "[f] (") {
		t.Errorf("describe: %s", d)
	}

	// With no audit configured nothing is logged, and /_tiers says so.
	srv2 := router(t, &Config{Tiers: map[string]Tier{"great": {BaseURL: "http://127.0.0.1:1/v1", Model: "g"}}})
	if got := tiersOf(srv2.URL)["great"]["log_bodies"]; got != false {
		t.Errorf("no audit: %v", got)
	}
}

// --- language normalisation ------------------------------------------------

func langBackend(t *testing.T, status int, ctype, reply string) *stub {
	return newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(status)
		io.WriteString(w, reply)
	})
}

func langUpload(t *testing.T, srv *httptest.Server, extra ...formPart) (*http.Response, []byte) {
	t.Helper()
	body, ctype := uploadWith(t, extra...)
	return post(t, srv.URL+"/v1/audio/transcriptions", ctype, body, true)
}

func TestLanguageNormalizedToCode(t *testing.T) {
	const reply = `{"text":"Hi <b> & é","language":"English","duration":1.50,"segments":[{"id":0}]}`
	srv := router(t, transcribeCfg(langBackend(t, 200, "application/json", reply)))
	resp, raw := langUpload(t, srv)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	if resp.ContentLength != int64(len(raw)) || resp.Header.Get("Content-Length") != strconv.Itoa(len(raw)) {
		t.Errorf("Content-Length %q, body %d bytes", resp.Header.Get("Content-Length"), len(raw))
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	want := map[string]string{"text": `"Hi <b> & é"`, "language": `"en"`, "duration": `1.50`, "segments": `[{"id":0}]`}
	if len(got) != len(want) {
		t.Errorf("fields: %s", raw)
	}
	for k, v := range want {
		if string(got[k]) != v {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}
}

func TestLanguagePassThroughAndLowerCase(t *testing.T) {
	same := []string{
		`{"text":"x","language":"en"}`,
		`{"text":"x","language":null}`,
		`{"text":"x"}`,
		`{"text":"x","language":"Cantonese"}`,
		`{"text":"x","language":"Klingon"}`,
		`{"text":"x","language":12}`,
		"{ \"text\": \"x\",\n \"language\" : \"Klingon\" }",
	}
	for _, reply := range same {
		srv := router(t, transcribeCfg(langBackend(t, 200, "application/json", reply)))
		resp, raw := langUpload(t, srv)
		if resp.StatusCode != 200 || string(raw) != reply {
			t.Errorf("%s: got %d %q", reply, resp.StatusCode, raw)
		}
	}
	for _, name := range []string{"english", " ENGLISH ", "English"} {
		reply := `{"text":"x","language":"` + name + `"}`
		srv := router(t, transcribeCfg(langBackend(t, 200, "application/json", reply)))
		_, raw := langUpload(t, srv)
		var got struct{ Language string }
		json.Unmarshal(raw, &got)
		if got.Language != "en" {
			t.Errorf("%q -> %s", name, raw)
		}
	}
}

func TestLanguageUntouchedOnError(t *testing.T) {
	const reply = `{"error":"nope","language":"English"}`
	srv := router(t, transcribeCfg(langBackend(t, 500, "application/json", reply)))
	resp, raw := langUpload(t, srv)
	if resp.StatusCode != 500 || string(raw) != reply {
		t.Errorf("got %d %q", resp.StatusCode, raw)
	}
}

func TestLanguageTextFormatStillOnlyText(t *testing.T) {
	srv := router(t, transcribeCfg(langBackend(t, 200, "application/json", `{"text":"hello","language":"English"}`)))
	resp, raw := langUpload(t, srv, formPart{name: "response_format", data: []byte("text")})
	if resp.StatusCode != 200 || string(raw) != "hello" {
		t.Errorf("got %d %q", resp.StatusCode, raw)
	}
}

func TestLanguageStreamUntouched(t *testing.T) {
	const reply = "data: {\"type\":\"transcript.text.done\",\"text\":\"Hello\",\"language\":\"English\"}\n\n"
	srv := router(t, transcribeCfg(langBackend(t, 200, "text/event-stream", reply)))
	resp, raw := langUpload(t, srv, formPart{name: "stream", data: []byte("true")})
	if resp.StatusCode != 200 || string(raw) != reply {
		t.Errorf("got %d %q", resp.StatusCode, raw)
	}
}

func TestLanguageChatTierUntouched(t *testing.T) {
	// Backend model equals the tier name, so the leak rewrite has nothing to do.
	const reply = `{"model":"great","language":"English","choices":[]}`
	back := langBackend(t, 200, "application/json", reply)
	cfg := &Config{Tiers: map[string]Tier{"great": {BaseURL: back.URL + "/v1", Model: "great"}}}
	srv := router(t, cfg)
	resp, raw := post(t, srv.URL+"/v1/chat/completions", "application/json",
		[]byte(`{"model":"great","messages":[{"role":"user","content":"hi"}]}`), true)
	if resp.StatusCode != 200 || string(raw) != reply {
		t.Errorf("got %d %q", resp.StatusCode, raw)
	}
}

func TestLanguageNormalizedAudit(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  bool
	}{
		{`{"text":"x","language":"English"}`, true},
		{`{"text":"x","language":"en"}`, false},
	} {
		dir := t.TempDir()
		cfg := transcribeCfg(langBackend(t, 200, "application/json", tc.reply))
		t0 := cfg.Tiers["transcribe-great"]
		t0.LogBodies = boolp(false)
		cfg.Tiers["transcribe-great"] = t0
		cfg.Audit = &Audit{Dir: dir}
		srv := router(t, cfg)
		if resp, raw := langUpload(t, srv); resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		rec := auditRecords(t, dir, 1)[0]
		got, present := rec["language_normalized"]
		if tc.want && got != true || !tc.want && present {
			t.Errorf("%s: language_normalized = %v (present %v)", tc.reply, got, present)
		}
	}
}

// --- client keys: harness --------------------------------------------------

// Every id, secret and label below is made up.
const (
	lmIDA     = "TestAaaa"
	lmSecretA = "madeUpSecretAAAAAAAA"
	lmIDB     = "TestBbbb"
	lmSecretB = "madeUpSecretBBBBBBBB"
	lmKeyA    = "sk-lm-" + lmIDA + ":" + lmSecretA
	lmKeyB    = "sk-lm-" + lmIDB + ":" + lmSecretB

	bogusKey    = "sk-lm-AAAAAAAA:bogusbogusbogusbogus"
	createdMS   = 1782472283680
	createdText = "2026-06-26T11:11:23Z" // createdMS in UTC, to the second
	openWarning = "WARNING: allow_unauthenticated is set, no API key is required"
)

func sha512b64(secret string) string {
	d := sha512.Sum512([]byte(secret))
	return base64.StdEncoding.EncodeToString(d[:])
}

// keysCLI runs `llm-router keys args...`.
func keysCLI(stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = runKeys(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func mustKeys(t *testing.T, stdin string, args ...string) (stdout, stderr string) {
	t.Helper()
	code, stdout, stderr := keysCLI(stdin, args...)
	if code != 0 {
		t.Fatalf("keys %v: exit %d\nstdout: %s\nstderr: %s", args, code, stdout, stderr)
	}
	return stdout, stderr
}

// addKey stores an existing made-up key with `keys add --stdin`.
func addKey(t *testing.T, file, key, label string) {
	t.Helper()
	mustKeys(t, key+"\n", "add", "--file", file, "--label", label, "--stdin")
}

// fileKey is a key file entry for the made-up key id:secret.
func fileKey(id, secret, label string) map[string]any {
	e := map[string]any{"id": id, "sha512": sha512b64(secret)}
	if label != "" {
		e["label"] = label
	}
	return e
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, path, string(raw))
}

func writeRaw(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeKeys(t *testing.T, path string, entries ...map[string]any) {
	t.Helper()
	if entries == nil {
		entries = []map[string]any{}
	}
	writeJSON(t, path, map[string]any{"version": 1, "keys": entries})
}

// writeTiers writes a config with the chat tier "fast" on backend and the given
// top-level settings, which is where the credentials go.
func writeTiers(t *testing.T, path, backend string, settings map[string]any) {
	t.Helper()
	cfg := map[string]any{
		"listen": "127.0.0.1:0",
		"tiers":  map[string]any{"fast": map[string]any{"base_url": backend + "/v1", "model": "m"}},
	}
	for k, v := range settings {
		cfg[k] = v
	}
	writeJSON(t, path, cfg)
}

const noBackend = "http://127.0.0.1:1"

func mustLoad(t *testing.T, path string) *Config {
	t.Helper()
	c, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return c
}

func chatStub(t *testing.T) *stub {
	return newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"m","choices":[]}`)
	})
}

// call sends one request, with no Authorization header when bearer is "".
func call(t *testing.T, method, url, bearer, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// guardedRoutes is one request for each route that needs a key.
var guardedRoutes = []struct{ method, path, body string }{
	{http.MethodGet, "/v1/models", ""},
	{http.MethodGet, "/api/v1/models", ""},
	{http.MethodGet, "/_tiers", ""},
	{http.MethodPost, "/v1/chat/completions", `{"model":"fast","messages":[]}`},
}

// wantEverywhere expects one status from every guarded route.
func wantEverywhere(t *testing.T, srv *httptest.Server, bearer string, want int) {
	t.Helper()
	for _, r := range guardedRoutes {
		if got, body := call(t, r.method, srv.URL+r.path, bearer, r.body); got != want {
			t.Errorf("%s %s with bearer %q: status %d, want %d: %s", r.method, r.path, bearer, got, want, body)
		}
	}
}

// wantModels expects a status from /v1/models.
func wantModels(t *testing.T, srv *httptest.Server, bearer string, want int) {
	t.Helper()
	if got, body := call(t, http.MethodGet, srv.URL+"/v1/models", bearer, ""); got != want {
		t.Errorf("/v1/models with bearer %q: status %d, want %d: %s", bearer, got, want, body)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// storedKeys is the key file as written, read without the code under test.
func storedKeys(t *testing.T, path string) []map[string]any {
	t.Helper()
	var f struct {
		Version int              `json:"version"`
		Keys    []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal([]byte(readFile(t, path)), &f); err != nil {
		t.Fatalf("key file is not JSON: %v", err)
	}
	if f.Version != 1 || f.Keys == nil {
		t.Fatalf("not a version 1 key file with a list of keys: %s", readFile(t, path))
	}
	return f.Keys
}

func storedKey(t *testing.T, path, id string) map[string]any {
	t.Helper()
	for _, e := range storedKeys(t, path) {
		if e["id"] == id {
			return e
		}
	}
	t.Fatalf("%s is not in the key file", id)
	return nil
}

func wantMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s: mode %04o, want %04o", path, got, want)
	}
}

func wantAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s should not exist: %v", path, err)
	}
}

// dirNames lists a directory, to catch temporary files left behind.
func dirNames(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

type lmToken struct{ identifier, hash, label string }

// writeLMStore writes a made-up permissions-store.json, with the fields an
// import is meant to ignore.
func writeLMStore(t *testing.T, path string, tokens ...lmToken) {
	t.Helper()
	list := []map[string]any{}
	for _, k := range tokens {
		list = append(list, map[string]any{
			"clientIdentifier":          k.identifier,
			"clientPasskeySHA512Base64": k.hash,
			"label":                     k.label,
			"createdAt":                 createdMS,
			"lastUsedAt":                nil,
			"permissions":               map[string]any{"dynamicRemoteMcpServer": "allowAll", "pluginUse": "allowAll"},
		})
	}
	writeJSON(t, path, map[string]any{"json": map[string]any{
		"tokenMode":         "required",
		"tokens":            list,
		"serverPermissions": map[string]any{"anything": "allowAll"},
	}})
}

var (
	lmTokenA = lmToken{lmIDA, sha512b64(lmSecretA), "Made-up client A"}
	lmTokenB = lmToken{lmIDB, sha512b64(lmSecretB), "Made-up client B"}
)

// wantLine expects one output line that starts its report with status and
// names the key as "id  label".
func wantLine(t *testing.T, out, status, id, label string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, status) && strings.Contains(line, id+"  "+label) {
			return
		}
	}
	t.Errorf("no %q line for %s  %s in:\n%s", status, id, label, out)
}

// --- client keys: LM Studio import -----------------------------------------

func TestImportedLMStudioKeysAreAccepted(t *testing.T) {
	dir := t.TempDir()
	store, file := filepath.Join(dir, "permissions-store.json"), filepath.Join(dir, "keys.json")
	writeLMStore(t, store, lmTokenA, lmTokenB)
	before := readFile(t, store)
	mustKeys(t, "", "import-lmstudio", "--file", file, "--from", store)
	if readFile(t, store) != before {
		t.Error("the import changed LM Studio's file")
	}
	for _, secret := range []string{lmSecretA, lmSecretB} {
		if strings.Contains(readFile(t, file), secret) {
			t.Error("the key file holds a secret")
		}
	}

	back := chatStub(t)
	path := filepath.Join(dir, "tiers.json")
	writeTiers(t, path, back.URL, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))

	wantEverywhere(t, srv, lmKeyA, 200)
	wantModels(t, srv, lmKeyB, 200)
	for _, bad := range []string{
		"sk-lm-" + lmIDA + ":wrongwrongwrongwrong",
		"sk-lm-" + lmIDA + ":" + lmSecretB, // another key's secret
		"sk-lm-TestZzzz:" + lmSecretA,      // unknown id, real secret
		lmSecretA,                          // the secret alone
		"sk-lm-" + lmIDA + ":",             // no secret
		"sk-lm-" + lmIDA,                   // the id alone
		":" + lmSecretA,                    // no id
		lmKeyA + "x",
		"sk-lm-" + lmIDA + ":" + lmKeyA,
		"sk-lm-" + lmIDA + ":" + sha512b64(lmSecretA), // the stored hash is not a key
	} {
		wantModels(t, srv, bad, 401)
	}
}

func TestImportWritesTheDocumentedEntries(t *testing.T) {
	dir := t.TempDir()
	store, file := filepath.Join(dir, "permissions-store.json"), filepath.Join(dir, "keys.json")
	writeLMStore(t, store, lmTokenB, lmTokenA) // out of order
	stdout, _ := mustKeys(t, "", "import-lmstudio", "--file", file, "--from", store)
	wantLine(t, stdout, "added", "sk-lm-"+lmIDA, lmTokenA.label)
	wantLine(t, stdout, "added", "sk-lm-"+lmIDB, lmTokenB.label)
	if !strings.Contains(stdout, "2 added") {
		t.Errorf("no total: %s", stdout)
	}
	wantMode(t, file, 0o600)

	entries := storedKeys(t, file)
	if len(entries) != 2 || entries[0]["id"] != "sk-lm-"+lmIDA || entries[1]["id"] != "sk-lm-"+lmIDB {
		t.Fatalf("want two keys sorted by id: %v", entries)
	}
	a := entries[0]
	if a["sha512"] != lmTokenA.hash || a["label"] != lmTokenA.label || a["source"] != "lmstudio-import" {
		t.Errorf("entry: %v", a)
	}
	created, _ := a["created"].(string)
	got, err := time.Parse(time.RFC3339, created)
	if err != nil || !strings.HasSuffix(created, "Z") || got.UTC().Format(time.RFC3339) != createdText {
		t.Errorf("created %q, want %s in UTC: %v", created, createdText, err)
	}
	if len(a) != 5 {
		t.Errorf("an ignored field was carried over: %v", a)
	}
}

func TestImportIsRepeatable(t *testing.T) {
	dir := t.TempDir()
	store, file := filepath.Join(dir, "permissions-store.json"), filepath.Join(dir, "keys.json")
	writeLMStore(t, store, lmTokenA, lmTokenB)

	stdout, _ := mustKeys(t, "", "import-lmstudio", "--file", file, "--from", store, "--dry-run")
	if !strings.Contains(stdout, "2 would be added") {
		t.Errorf("dry run total: %s", stdout)
	}
	wantAbsent(t, file)

	// A key from elsewhere survives an import.
	addKey(t, file, "sk-xx-other:madeUpOtherSecret", "made-up other")
	mustKeys(t, "", "import-lmstudio", "--file", file, "--from", store)
	if n := len(storedKeys(t, file)); n != 3 {
		t.Fatalf("%d keys, want 3", n)
	}
	before := readFile(t, file)

	for _, extra := range [][]string{nil, {"--dry-run"}, {"--replace"}} {
		args := append([]string{"import-lmstudio", "--file", file, "--from", store}, extra...)
		stdout, _ := mustKeys(t, "", args...)
		wantLine(t, stdout, "unchanged", "sk-lm-"+lmIDA, lmTokenA.label)
		wantLine(t, stdout, "unchanged", "sk-lm-"+lmIDB, lmTokenB.label)
		if strings.Contains(stdout, "added  sk-lm-") || strings.Contains(stdout, "replaced  sk-lm-") {
			t.Errorf("%v: %s", extra, stdout)
		}
		if readFile(t, file) != before {
			t.Errorf("%v: an unchanged import rewrote the keys", extra)
		}
	}
}

func TestImportChangedHashNeedsReplace(t *testing.T) {
	dir := t.TempDir()
	store, file := filepath.Join(dir, "permissions-store.json"), filepath.Join(dir, "keys.json")
	writeLMStore(t, store, lmTokenA, lmTokenB)
	mustKeys(t, "", "import-lmstudio", "--file", file, "--from", store)
	before := readFile(t, file)

	const newSecret = "madeUpSecretNNNNNNNN"
	changed := lmToken{lmIDA, sha512b64(newSecret), "Made-up client A, reissued"}
	fresh := lmToken{"TestCccc", sha512b64("madeUpSecretCCCCCCCC"), "Made-up client C"}
	writeLMStore(t, store, fresh, changed, lmTokenB)

	code, stdout, stderr := keysCLI("", "import-lmstudio", "--file", file, "--from", store)
	if code == 0 {
		t.Fatalf("a changed hash was accepted without --replace: %s", stdout)
	}
	if !strings.Contains(stdout+stderr, "sk-lm-"+lmIDA) {
		t.Errorf("the error does not name the id: %s%s", stdout, stderr)
	}
	if readFile(t, file) != before {
		t.Error("a refused import wrote something")
	}
	if strings.Contains(stdout, "added  sk-lm-TestCccc") {
		t.Errorf("a refused import reported a key as added: %s", stdout)
	}

	keysCLI("", "import-lmstudio", "--file", file, "--from", store, "--replace", "--dry-run")
	if readFile(t, file) != before {
		t.Error("a dry run wrote something")
	}

	stdout, _ = mustKeys(t, "", "import-lmstudio", "--file", file, "--from", store, "--replace")
	wantLine(t, stdout, "replaced", "sk-lm-"+lmIDA, changed.label)
	wantLine(t, stdout, "unchanged", "sk-lm-"+lmIDB, lmTokenB.label)
	wantLine(t, stdout, "added", "sk-lm-TestCccc", fresh.label)
	if got := storedKey(t, file, "sk-lm-"+lmIDA)["sha512"]; got != changed.hash {
		t.Error("the hash was not replaced")
	}
	if n := len(storedKeys(t, file)); n != 3 {
		t.Errorf("%d keys, want 3", n)
	}
	if code, _, _ := keysCLI(lmKeyA, "check", "--file", file, "--stdin"); code != 1 {
		t.Errorf("the old key still checks: exit %d", code)
	}
	mustKeys(t, "sk-lm-"+lmIDA+":"+newSecret, "check", "--file", file, "--stdin")
}

// One token that is invalid or conflicts means nothing is written at all.
func TestImportRefusalWritesNothing(t *testing.T) {
	raw := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	good := sha512b64("madeUpSecretCCCCCCCC")
	long := strings.Repeat("a", 65)
	for name, bad := range map[string]lmToken{
		"hash is not base64":        {"TestCccc", "!!! not base64 !!!", "x"},
		"hash of 32 bytes":          {"TestCccc", raw(32), "x"},
		"hash of 63 bytes":          {"TestCccc", raw(63), "x"},
		"hash of 65 bytes":          {"TestCccc", raw(65), "x"},
		"hash missing":              {"TestCccc", "", "x"},
		"hash unpadded":             {"TestCccc", strings.TrimRight(good, "="), "x"},
		"identifier empty":          {"", good, "x"},
		"identifier with space":     {"has space", good, "x"},
		"identifier with colon":     {"ab:cd", good, "x"},
		"identifier with dash":      {"ab-cd", good, "x"},
		"identifier underscore":     {"ab_cd", good, "x"},
		"identifier not ascii":      {"abcdé", good, "x"},
		"identifier of 65":          {long, good, "x"},
		"identifier too long an id": {long[:64], good, "x"},
		"same id twice":             {lmIDA, good, "x"},
		"conflicts with the file":   {"TestDddd", good, "x"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store, file := filepath.Join(dir, "permissions-store.json"), filepath.Join(dir, "keys.json")
			run := func(extra ...string) int {
				code, stdout, _ := keysCLI("", append([]string{"import-lmstudio", "--file", file, "--from", store}, extra...)...)
				if strings.Contains(stdout, "added  sk-lm-"+lmIDA) && code != 0 {
					t.Errorf("a refused import reported a key as added: %s", stdout)
				}
				return code
			}

			// Onto no file: none appears, nor any temporary one.
			if name != "conflicts with the file" {
				writeLMStore(t, store, lmTokenA, bad, lmTokenB)
				if run() == 0 {
					t.Error("accepted")
				}
				wantAbsent(t, file)
				if got := dirNames(t, dir); got != "permissions-store.json" {
					t.Errorf("left behind: %s", got)
				}
			}

			// Onto a file holding another hash for TestDddd: not a byte moves,
			// whether or not --replace would have dealt with a conflict.
			writeKeys(t, file, fileKey("sk-lm-TestDddd", "madeUpSecretDDDDDDDD", "kept"))
			before := readFile(t, file)
			writeLMStore(t, store, lmTokenA, bad, lmTokenB)
			if name == "conflicts with the file" {
				if run() == 0 {
					t.Error("accepted")
				}
			} else {
				writeLMStore(t, store, lmTokenA,
					lmToken{"TestDddd", sha512b64("madeUpSecretEEEEEEEE"), "new"}, bad, lmTokenB)
				if run() == 0 || run("--replace") == 0 {
					t.Error("accepted")
				}
			}
			if readFile(t, file) != before {
				t.Errorf("a refused import wrote: %s", readFile(t, file))
			}
			if got := dirNames(t, dir); got != "keys.json permissions-store.json" {
				t.Errorf("left behind: %s", got)
			}
		})
	}
}

func TestKeysNeverPrintAHash(t *testing.T) {
	logged := captureLog(t)
	dir := t.TempDir()
	store, file := filepath.Join(dir, "permissions-store.json"), filepath.Join(dir, "keys.json")

	secrets := []string{lmSecretA, lmSecretB, "madeUpSecretNNNNNNNN", "madeUpSecretSSSSSSSS"}
	var hashes []string
	for _, s := range secrets {
		d := sha512.Sum512([]byte(s))
		hashes = append(hashes, base64.StdEncoding.EncodeToString(d[:]), hex.EncodeToString(d[:]))
	}
	tooLong := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xab, 0x3c, 0x91}, 30))
	short := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5e, 0x17}, 16))
	hashes = append(hashes, tooLong, short)

	var output strings.Builder
	run := func(stdin string, args ...string) {
		_, stdout, stderr := keysCLI(stdin, args...)
		output.WriteString(stdout + stderr)
	}
	imp := func(extra ...string) {
		run("", append([]string{"import-lmstudio", "--file", file, "--from", store}, extra...)...)
	}

	writeLMStore(t, store, lmTokenA, lmTokenB)
	imp("--dry-run")
	imp()
	imp()
	writeLMStore(t, store, lmToken{lmIDA, sha512b64("madeUpSecretNNNNNNNN"), "changed"})
	imp()
	imp("--dry-run")
	imp("--replace")
	run(lmKeyA, "add", "--file", file, "--label", "again", "--stdin") // conflicts
	run("sk-xx-new:madeUpSecretSSSSSSSS", "add", "--file", file, "--label", "s", "--stdin")
	run(lmKeyB, "check", "--file", file, "--stdin")
	run(lmKeyA, "check", "--file", file, "--stdin")
	run("", "list", "--file", file)
	run("", "revoke", "--file", file, "sk-xx-new")
	run("", "revoke", "--file", file, "sk-xx-new")
	for _, hash := range []string{tooLong, short} {
		writeLMStore(t, store, lmToken{"TestCccc", hash, "bad"})
		imp()
	}
	// A store cut off in the middle, and one with a hash in the wrong place.
	writeRaw(t, store, `{"json":{"tokens":[{"clientPasskeySHA512Base64":"`+hashes[0]+`"`)
	imp()
	writeRaw(t, store, `{"json":{"tokens":[{"clientIdentifier":"TestCccc","createdAt":"`+hashes[0]+`"}]}}`)
	imp()
	// A damaged key file.
	writeLMStore(t, store, lmTokenA)
	for _, damaged := range []string{
		`{"version":1,"keys":[{"id":"a","sha512":"` + hashes[0] + `"`,
		`{"version":1,"keys":[{"id":"a","sha512":"` + short + `"}]}`,
		`{"version":1,"keys":[{"id":"a","sha512":"` + tooLong + `"}]}`,
	} {
		writeRaw(t, file, damaged)
		imp()
		run("", "list", "--file", file)
		run(lmKeyA, "check", "--file", file, "--stdin")
		path := filepath.Join(dir, "tiers.json")
		writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
		if _, err := loadConfig(path); err == nil {
			t.Error("a damaged key file loaded")
		} else {
			output.WriteString(err.Error() + "\n")
		}
	}

	all := output.String() + logged.String()
	for _, h := range hashes {
		if strings.Contains(all, h[:16]) {
			t.Errorf("a hash (%s...) was printed:\n%s", h[:8], all)
		}
	}
	for _, s := range secrets {
		if strings.Contains(all, s) {
			t.Errorf("a secret was printed:\n%s", all)
		}
	}
}

// --- client keys: add, list, check, revoke ---------------------------------

func TestKeysAddGenerates(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "made", "here")
	file := filepath.Join(parent, "keys.json")

	shape := regexp.MustCompile(`^(sk-lr-[A-Za-z0-9]{8}):([A-Za-z0-9]{32})\n$`)
	stdout, stderr := mustKeys(t, "", "add", "--file", file, "--label", "made-up generated")
	m := shape.FindStringSubmatch(stdout)
	if m == nil {
		t.Fatalf("stdout should be the key alone on a line: %q", stdout)
	}
	key, id, secret := strings.TrimSuffix(stdout, "\n"), m[1], m[2]
	if strings.Contains(stderr, secret) {
		t.Errorf("the secret is on stderr too: %q", stderr)
	}
	wantMode(t, file, 0o600)
	wantMode(t, parent, 0o700)
	if got := dirNames(t, parent); got != "keys.json" {
		t.Errorf("left behind: %s", got)
	}

	raw := readFile(t, file)
	for _, plain := range []string{secret, key, hex.EncodeToString([]byte(secret)),
		base64.StdEncoding.EncodeToString([]byte(secret))} {
		if strings.Contains(raw, plain) {
			t.Errorf("the key file holds the plaintext secret: %s", raw)
		}
	}
	e := storedKey(t, file, id)
	if e["sha512"] != sha512b64(secret) || e["source"] != "generated" || e["label"] != "made-up generated" {
		t.Errorf("entry: %v", e)
	}
	created, _ := e["created"].(string)
	if at, err := time.Parse(time.RFC3339, created); err != nil || time.Since(at).Abs() > time.Minute {
		t.Errorf("created %q: %v", created, err)
	}

	stdout, _ = mustKeys(t, key+"\n", "check", "--file", file, "--stdin")
	if stdout != "ok "+id+"\n" {
		t.Errorf("check said %q", stdout)
	}
	path := filepath.Join(dir, "tiers.json")
	writeTiers(t, path, chatStub(t).URL, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))
	wantEverywhere(t, srv, key, 200)
	wantModels(t, srv, id+":"+strings.Repeat("A", 32), 401)

	second, _ := mustKeys(t, "", "add", "--file", file, "--label", "another")
	m2 := shape.FindStringSubmatch(second)
	if m2 == nil || m2[1] == id || m2[2] == secret {
		t.Errorf("a second key should differ: %q", second)
	}

	stdout, _ = mustKeys(t, "", "add", "--file", file, "--label", "prefixed", "--prefix", "sk-made_up")
	if !regexp.MustCompile(`^sk-made_up-[A-Za-z0-9]{8}:[A-Za-z0-9]{32}\n$`).MatchString(stdout) {
		t.Errorf("--prefix: %q", stdout)
	}
	mustKeys(t, stdout, "check", "--file", file, "--stdin")
}

func TestKeysAddRefusals(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "keys.json")
	refused := func(args ...string) {
		t.Helper()
		code, stdout, _ := keysCLI("", append([]string{"add", "--file", file}, args...)...)
		if code == 0 || stdout != "" {
			t.Errorf("add %q: exit %d, stdout %q", args, code, stdout)
		}
	}
	for _, prefix := range []string{"a:b", ":", "sk:", "-lead", "_lead", "has space", "", "é",
		"new\nline", strings.Repeat("p", 60), strings.Repeat("p", 65)} {
		refused("--label", "x", "--prefix", prefix)
	}
	refused() // no --label
	wantAbsent(t, file)
}

// "--label --stdin" is a label left out, not a label: taking it would print a
// new key and never read the one on stdin.
func TestKeysAddRefusesAFlagAsLabel(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	for _, args := range [][]string{
		{"--label", "--stdin"},
		{"--label", "--replace", "--stdin"},
		{"--label", "-x", "--stdin"},
		{"--label", "--replace"},
		{"--label=-x"},
	} {
		code, stdout, _ := keysCLI("sk-xx-old:madeUpOld", append([]string{"add", "--file", file}, args...)...)
		if code != 2 || stdout != "" {
			t.Errorf("add %q: exit %d, stdout %q", args, code, stdout)
		}
	}
	wantAbsent(t, file)
	// A dash further in is part of an ordinary label.
	mustKeys(t, "", "add", "--file", file, "--label", "made-up - label")
}

// The generated characters must not favour any part of the alphabet, as taking
// a random byte modulo 62 would (the first eight would gain a quarter).
func TestRandomKeyCharactersAreUnbiased(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	const each = 10000
	s, err := randomAlnum(each * len(alphabet))
	if err != nil {
		t.Fatal(err)
	}
	count := map[rune]int{}
	for _, r := range s {
		count[r]++
	}
	if len(count) != len(alphabet) {
		t.Fatalf("%d distinct characters, want %d", len(count), len(alphabet))
	}
	for _, r := range alphabet {
		// Six standard deviations either way.
		if n := count[r]; n < each-600 || n > each+600 {
			t.Errorf("%q drawn %d times, want about %d", r, n, each)
		}
	}
}

func TestKeysAddStdin(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "keys.json")
	path := filepath.Join(dir, "tiers.json")

	// Both shapes in use: LM Studio's, and a router-only one.
	shapes := []struct{ id, secret, stdin string }{
		{"sk-lm-TestCccc", "madeUpSecretCCCCCCCC", "%s\n"},
		{"sk-xx-0a1b2c3d", "0123456789abcdefghijklmnopqrstuvwxyz0123456789ab", "  \t%s \r\n"},
		{"sk-xx-colon", "part-one:part-two", "%s"}, // split at the first ':'
	}
	if len(shapes[0].secret) != 20 || len(shapes[1].secret) != 48 {
		t.Fatal("test secrets are the wrong length")
	}
	for _, k := range shapes {
		key := k.id + ":" + k.secret
		stdout, stderr := mustKeys(t, fmt.Sprintf(k.stdin, key),
			"add", "--file", file, "--label", "made-up "+k.id, "--stdin")
		if stdout != k.id+"\n" {
			t.Errorf("stdout %q, want the id only", stdout)
		}
		if strings.Contains(stderr, k.secret) {
			t.Errorf("stderr holds the secret: %q", stderr)
		}
		e := storedKey(t, file, k.id)
		if e["sha512"] != sha512b64(k.secret) || e["source"] != "stdin" || e["label"] != "made-up "+k.id {
			t.Errorf("entry: %v", e)
		}
		if strings.Contains(readFile(t, file), k.secret) {
			t.Error("the key file holds the secret")
		}
		if out, _ := mustKeys(t, key, "check", "--file", file, "--stdin"); out != "ok "+k.id+"\n" {
			t.Errorf("check said %q", out)
		}
	}
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))
	for _, k := range shapes {
		wantModels(t, srv, k.id+":"+k.secret, 200)
	}
	wantModels(t, srv, "sk-xx-colon:part-one", 401)

	id, secret := shapes[0].id, shapes[0].secret
	before := readFile(t, file)
	stdout, stderr := mustKeys(t, id+":"+secret, "add", "--file", file, "--label", "again", "--stdin")
	if !strings.Contains(stdout+stderr, "unchanged") || stdout != id+"\n" {
		t.Errorf("same key again: %q %q", stdout, stderr)
	}
	if readFile(t, file) != before {
		t.Error("the same key again rewrote the file")
	}

	const other = "madeUpSecretOOOOOOOO"
	code, stdout, stderr := keysCLI(id+":"+other, "add", "--file", file, "--label", "new", "--stdin")
	if code == 0 {
		t.Fatal("a different secret was accepted without --replace")
	}
	if strings.Contains(stdout+stderr, other) || strings.Contains(stdout+stderr, secret) {
		t.Errorf("the refusal prints a secret: %q %q", stdout, stderr)
	}
	if readFile(t, file) != before {
		t.Error("a refused add wrote something")
	}
	mustKeys(t, id+":"+other, "add", "--file", file, "--label", "new", "--stdin", "--replace")
	if n := len(storedKeys(t, file)); n != len(shapes) {
		t.Errorf("%d keys after --replace", n)
	}
	mustKeys(t, id+":"+other, "check", "--file", file, "--stdin")
	if code, _, _ := keysCLI(id+":"+secret, "check", "--file", file, "--stdin"); code != 1 {
		t.Errorf("the replaced key still checks: exit %d", code)
	}
}

func TestKeysAddStdinRefusals(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	const mark = "MADEUPSECRETMARK"
	for name, stdin := range map[string]string{
		"nothing":        "",
		"only space":     "  \n",
		"no colon":       "sk-xx-" + mark,
		"no secret":      "sk-xx-" + mark + ":",
		"no id":          ":" + mark,
		"space in id":    "sk xx:" + mark,
		"id starts '-'":  "-sk:" + mark,
		"id of 65":       strings.Repeat("i", 65) + ":" + mark,
		"two keys":       "sk-xx-one:" + mark + "\nsk-xx-two:" + mark + "\n",
		"header pasted":  "Bearer sk-xx-one:" + mark,
		"space inside":   "sk-xx-one:" + mark + " tail",
		"id is not text": "sk/xx:" + mark,
	} {
		code, stdout, stderr := keysCLI(stdin, "add", "--file", file, "--label", "x", "--stdin")
		if code == 0 || stdout != "" {
			t.Errorf("%s: exit %d, stdout %q", name, code, stdout)
		}
		if strings.Contains(stdout+stderr, mark) {
			t.Errorf("%s: the refusal quotes the input: %q", name, stderr)
		}
	}
	wantAbsent(t, file)
}

func TestKeysCheck(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	writeKeys(t, file, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))
	for stdin, want := range map[string]struct {
		code int
		out  string
	}{
		lmKeyA:                  {0, "ok sk-lm-" + lmIDA + "\n"},
		lmKeyA + "\n":           {0, "ok sk-lm-" + lmIDA + "\n"},
		lmKeyB:                  {1, "no\n"},
		"sk-lm-" + lmIDA + ":x": {1, "no\n"},
		lmSecretA:               {1, "no\n"},
		"sk-lm-" + lmIDA + ":":  {1, "no\n"},
	} {
		code, stdout, stderr := keysCLI(stdin, "check", "--file", file, "--stdin")
		if code != want.code || stdout != want.out {
			t.Errorf("check %q: exit %d %q, want %d %q", stdin, code, stdout, want.code, want.out)
		}
		if strings.Contains(stdout+stderr, lmSecretA) || strings.Contains(stdout+stderr, lmSecretB) {
			t.Errorf("check printed a secret: %q %q", stdout, stderr)
		}
	}
	code, stdout, _ := keysCLI(lmKeyA, "check", "--file", file+".absent", "--stdin")
	if code == 0 || strings.HasPrefix(stdout, "ok") {
		t.Errorf("check against no file: exit %d %q", code, stdout)
	}
	wantAbsent(t, file+".absent")
}

func TestKeysList(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	b := fileKey("sk-xx-bbbb", lmSecretB, "Second made-up label")
	b["created"], b["source"] = "2026-02-03T04:05:06Z", "stdin"
	a := fileKey("sk-xx-aaaa", lmSecretA, "First made-up label")
	a["created"], a["source"] = "2026-01-02T03:04:05Z", "generated"
	writeKeys(t, file, b, a)

	stdout, _ := mustKeys(t, "", "list", "--file", file)
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want one line per key: %q", stdout)
	}
	for i, pattern := range []string{
		`^sk-xx-aaaa\s+2026-01-02T03:04:05Z\s+generated\s+First made-up label$`,
		`^sk-xx-bbbb\s+2026-02-03T04:05:06Z\s+stdin\s+Second made-up label$`,
	} {
		if !regexp.MustCompile(pattern).MatchString(lines[i]) {
			t.Errorf("line %d %q does not match %s", i, lines[i], pattern)
		}
	}
	for _, h := range []string{sha512b64(lmSecretA), sha512b64(lmSecretB)} {
		if strings.Contains(stdout, h[:16]) {
			t.Errorf("list prints a hash: %q", stdout)
		}
	}
}

func TestKeyFileWrites(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "keys.json")
	writeKeys(t, file, fileKey("sk-xx-mmmm", "madeUpM", ""))
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	inode := func() os.FileInfo {
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	wantIDs := func(want string) {
		t.Helper()
		var ids []string
		for _, e := range storedKeys(t, file) {
			ids = append(ids, e["id"].(string))
		}
		if got := strings.Join(ids, " "); got != want {
			t.Errorf("ids %q, want %q", got, want)
		}
		wantMode(t, file, 0o600)
		if got := dirNames(t, dir); got != "keys.json" {
			t.Errorf("left behind: %s", got)
		}
	}

	// Each write is a new file renamed into place, sorted by id, mode 0600.
	was := inode()
	addKey(t, file, "sk-xx-zzzz:madeUpZ", "z")
	wantIDs("sk-xx-mmmm sk-xx-zzzz")
	if os.SameFile(was, inode()) {
		t.Error("add wrote the file in place")
	}
	addKey(t, file, "sk-xx-aaaa:madeUpA", "a")
	wantIDs("sk-xx-aaaa sk-xx-mmmm sk-xx-zzzz")
	was = inode()
	mustKeys(t, "", "revoke", "--file", file, "sk-xx-mmmm")
	wantIDs("sk-xx-aaaa sk-xx-zzzz")
	if os.SameFile(was, inode()) {
		t.Error("revoke wrote the file in place")
	}

	// An invalid file is an error, and is left for a person to look at.
	store := filepath.Join(t.TempDir(), "permissions-store.json")
	writeLMStore(t, store, lmTokenA)
	for _, damaged := range []string{`{not json`, `{"version":2,"keys":[]}`, ``} {
		writeRaw(t, file, damaged)
		for _, c := range []struct {
			stdin string
			args  []string
		}{
			{"", []string{"add", "--file", file, "--label", "x"}},
			{"sk-xx-new:madeUp", []string{"add", "--file", file, "--label", "x", "--stdin"}},
			{"", []string{"import-lmstudio", "--file", file, "--from", store}},
			{"", []string{"revoke", "--file", file, "sk-xx-aaaa"}},
			{"", []string{"list", "--file", file}},
			{"sk-xx-aaaa:madeUpA", []string{"check", "--file", file, "--stdin"}},
		} {
			code, stdout, _ := keysCLI(c.stdin, c.args...)
			if code == 0 {
				t.Errorf("%q: %v succeeded", damaged, c.args)
			}
			if c.args[0] == "add" && stdout != "" {
				t.Errorf("%q: a key was shown but not stored: %q", damaged, stdout)
			}
			if readFile(t, file) != damaged {
				t.Errorf("%q: %v rewrote an invalid file", damaged, c.args)
			}
		}
	}
}

// Renaming over a link replaces the link and leaves its target as it was, so
// a revoke would report success and revoke nothing.
func TestKeyFileWritesRefuseASymlink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "real.json"), filepath.Join(dir, "keys.json")
	writeKeys(t, target, fileKey("sk-xx-mmmm", "madeUpM", ""))
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "permissions-store.json")
	writeLMStore(t, store, lmTokenA)
	before := readFile(t, target)
	for _, c := range []struct {
		stdin string
		args  []string
	}{
		{"", []string{"add", "--file", link, "--label", "x"}},
		{"sk-xx-new:madeUp", []string{"add", "--file", link, "--label", "x", "--stdin"}},
		{"", []string{"import-lmstudio", "--file", link, "--from", store}},
		{"", []string{"revoke", "--file", link, "sk-xx-mmmm"}},
	} {
		code, stdout, stderr := keysCLI(c.stdin, c.args...)
		if code != 1 || stdout != "" || !strings.Contains(stderr, "symbolic link") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", c.args, code, stdout, stderr)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%v: the link was replaced: %v", c.args, err)
		}
		if readFile(t, target) != before {
			t.Errorf("%v: the target changed", c.args)
		}
	}

	// A link to nothing is refused too, not turned into a file.
	absent, dangling := filepath.Join(dir, "absent.json"), filepath.Join(dir, "dangling.json")
	if err := os.Symlink(absent, dangling); err != nil {
		t.Fatal(err)
	}
	if code, stdout, _ := keysCLI("", "add", "--file", dangling, "--label", "x"); code != 1 || stdout != "" {
		t.Errorf("add through a dangling link: exit %d, stdout %q", code, stdout)
	}
	wantAbsent(t, absent)
	if got := dirNames(t, dir); strings.Contains(got, "tmp-") {
		t.Errorf("left behind: %s", got)
	}
}

func TestKeysCommandLine(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	store := filepath.Join(t.TempDir(), "permissions-store.json")
	writeLMStore(t, store, lmTokenA)
	writeKeys(t, "keys.json", fileKey("sk-lm-"+lmIDA, lmSecretA, ""))
	before := readFile(t, "keys.json")

	for _, c := range []struct {
		stdin string
		args  []string // --file is added after the command
		tail  []string
	}{
		{"", []string{"import-lmstudio", "--from", store}, nil},
		{"", []string{"add", "--label", "x"}, nil},
		{"sk-xx-new:madeUp", []string{"add", "--label", "x", "--stdin"}, nil},
		{"", []string{"list"}, nil},
		{"", []string{"revoke"}, []string{"sk-lm-" + lmIDA}},
		{lmKeyA, []string{"check", "--stdin"}, nil},
	} {
		for _, file := range []string{"keys.json", "./keys.json", "~/keys.json", ""} {
			args := append([]string{}, c.args...)
			if file != "" {
				args = append(args, "--file", file)
			}
			args = append(args, c.tail...)
			code, stdout, _ := keysCLI(c.stdin, args...)
			if code == 0 || stdout != "" {
				t.Errorf("%v: exit %d, stdout %q: --file must be given and absolute", args, code, stdout)
			}
		}
	}
	if readFile(t, "keys.json") != before || dirNames(t, cwd) != "keys.json" {
		t.Errorf("a refused command wrote: %s", dirNames(t, cwd))
	}
	for _, args := range [][]string{nil, {"nonsense"}, {"--file", "/nowhere/keys.json"}} {
		if code, _, stderr := keysCLI("", args...); code == 0 || stderr == "" {
			t.Errorf("%v: exit %d %q", args, code, stderr)
		}
	}
}

func TestRevokedKeyIsRefusedAfterReload(t *testing.T) {
	logged := captureLog(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	addKey(t, file, lmKeyA, "a")
	addKey(t, file, lmKeyB, "b")
	writeTiers(t, path, chatStub(t).URL, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))
	w := newWatcher(path)
	wantModels(t, srv, lmKeyA, 200)

	mustKeys(t, "", "revoke", "--file", file, "sk-lm-"+lmIDA)
	w.poll()
	wantEverywhere(t, srv, lmKeyA, 401)
	wantModels(t, srv, lmKeyB, 200)

	before := readFile(t, file)
	for _, id := range []string{"sk-lm-" + lmIDA, "sk-lm-TestZzzz"} {
		if code, _, _ := keysCLI("", "revoke", "--file", file, id); code == 0 {
			t.Errorf("revoking %s, which is absent, succeeded", id)
		}
	}
	// A whole key given by mistake is refused without being repeated.
	code, stdout, stderr := keysCLI("", "revoke", "--file", file, lmKeyB)
	if code == 0 || strings.Contains(stdout+stderr, lmSecretB) {
		t.Errorf("revoke by whole key: exit %d %q %q", code, stdout, stderr)
	}
	if readFile(t, file) != before {
		t.Error("a refused revoke wrote something")
	}

	// Revoking the last key leaves a router that accepts nobody, not one that
	// accepts everybody.
	logged.reset()
	mustKeys(t, "", "revoke", "--file", file, "sk-lm-"+lmIDB)
	if n := len(storedKeys(t, file)); n != 0 {
		t.Fatalf("%d keys left", n)
	}
	w.poll()
	if !strings.Contains(logged.String(), "keys: 0 in key file") {
		t.Errorf("reload line: %q", logged.String())
	}
	for _, bearer := range []string{"", bogusKey, lmKeyA, lmKeyB} {
		wantEverywhere(t, srv, bearer, 401)
	}
}

// --- client keys: hot reload -----------------------------------------------

func TestKeyFileHotReload(t *testing.T) {
	logged := captureLog(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	addKey(t, file, lmKeyA, "a")
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	c := mustLoad(t, path)
	if d := describe(c); !strings.Contains(d, "keys: 1 in key file") {
		t.Errorf("routing line: %s", d)
	}
	srv := serve(t, c)

	// A change made between the load and the start of watching is not lost.
	addKey(t, file, lmKeyB, "b")
	w := newWatcher(path)
	wantModels(t, srv, lmKeyB, 401)
	w.poll()
	wantModels(t, srv, lmKeyB, 200)

	// Only the key file changes, and that is enough.
	tiers, _ := os.Stat(path)
	logged.reset()
	addKey(t, file, "sk-xx-cccc:madeUpC", "c")
	w.poll()
	wantModels(t, srv, "sk-xx-cccc:madeUpC", 200)
	if now, _ := os.Stat(path); !now.ModTime().Equal(tiers.ModTime()) {
		t.Fatal("the config was touched")
	}
	if got := logged.String(); !strings.Contains(got, "reloaded:") || !strings.Contains(got, "keys: 3 in key file") {
		t.Errorf("reload line: %q", got)
	}

	// The same size, a new hash.
	mustKeys(t, "sk-xx-cccc:madeUpN", "add", "--file", file, "--label", "c", "--stdin", "--replace")
	w.poll()
	wantModels(t, srv, "sk-xx-cccc:madeUpN", 200)
	wantModels(t, srv, "sk-xx-cccc:madeUpC", 401)

	// Nothing changed: nothing is reloaded.
	live := current.Load()
	w.poll()
	if current.Load() != live {
		t.Error("an unchanged poll reloaded")
	}

	good := readFile(t, file)
	h := sha512b64("madeUpD")
	entry := `{"id":"sk-xx-dddd","sha512":"` + h + `"}`
	for name, bad := range map[string]string{
		"not JSON":        `{"version":1,"keys":[`,
		"empty":           ``,
		"unknown field":   `{"version":1,"keys":[` + entry + `],"extra":1}`,
		"unknown version": `{"version":2,"keys":[` + entry + `]}`,
		"bad hash":        `{"version":1,"keys":[{"id":"sk-xx-dddd","sha512":"AAAA"}]}`,
		"duplicate id":    `{"version":1,"keys":[` + entry + `,` + entry + `]}`,
		"missing":         "-",
	} {
		t.Run(name, func(t *testing.T) {
			logged.reset()
			live := current.Load()
			if bad == "-" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			} else {
				writeRaw(t, file, bad)
			}
			w.poll()
			if current.Load() != live {
				t.Error("the config was swapped")
			}
			if !strings.Contains(logged.String(), "reload REFUSED") {
				t.Errorf("log: %q", logged.String())
			}
			if strings.Contains(logged.String(), h[:16]) {
				t.Errorf("the log quotes a hash: %q", logged.String())
			}
			wantModels(t, srv, lmKeyA, 200)
			wantModels(t, srv, "sk-xx-dddd:madeUpD", 401)
			wantModels(t, srv, "", 401)

			// Once the file is good again it is taken up.
			writeRaw(t, file, good)
			addKey(t, file, "sk-xx-eeee:madeUpE", "e")
			logged.reset()
			w.poll()
			if current.Load() == live || !strings.Contains(logged.String(), "reloaded:") {
				t.Errorf("the repaired file was not reloaded: %q", logged.String())
			}
			wantModels(t, srv, "sk-xx-eeee:madeUpE", 200)
			mustKeys(t, "", "revoke", "--file", file, "sk-xx-eeee")
			w.poll()
		})
	}
}

func TestKeyFileMustLoadAtStartup(t *testing.T) {
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	// Even with other ways in: a key file that was asked for is not optional.
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file, "client_api_keys": []string{testKey}})
	if _, err := loadConfig(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing key file: %v", err)
	}
	writeRaw(t, file, `{"version":1,`)
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "client_key_file") {
		t.Errorf("an invalid key file: %v", err)
	}
	writeKeys(t, file)
	mustLoad(t, path)
}

func TestReloadFollowsTheKeyFileNamed(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one.json"), filepath.Join(dir, "two.json")
	path := filepath.Join(dir, "tiers.json")
	writeKeys(t, one, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))

	// From static keys only to a key file that is not there yet.
	writeTiers(t, path, noBackend, map[string]any{"client_api_keys": []string{testKey}})
	srv := serve(t, mustLoad(t, path))
	w := newWatcher(path)
	later := filepath.Join(dir, "later.json")
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": later})
	w.poll()
	wantModels(t, srv, testKey, 200)
	writeKeys(t, later, fileKey("sk-lm-"+lmIDB, lmSecretB, ""))
	// The documented way to retry is to touch the config.
	at := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	w.poll()
	wantModels(t, srv, lmKeyB, 200)
	wantModels(t, srv, testKey, 401)

	writeTiers(t, path, noBackend, map[string]any{"client_key_file": one})
	w.poll()
	wantModels(t, srv, lmKeyA, 200)
	wantModels(t, srv, lmKeyB, 401)
	addKey(t, one, lmKeyB, "b")
	w.poll()
	wantModels(t, srv, lmKeyB, 200)

	writeTiers(t, path, noBackend, map[string]any{"client_key_file": two})
	writeKeys(t, two)
	w.poll()
	wantModels(t, srv, lmKeyA, 401)
	addKey(t, two, lmKeyA, "a")
	w.poll()
	wantModels(t, srv, lmKeyA, 200)
}

// Keys and routing are swapped together under live traffic; run with -race.
func TestKeyReloadUnderTraffic(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	addKey(t, file, lmKeyA, "a")
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))
	w := newWatcher(path)

	done := make(chan struct{})
	var wg sync.WaitGroup
	var refused atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
				req.Header.Set("Authorization", "Bearer "+lmKeyA)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					refused.Add(1)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					refused.Add(1)
					return
				}
			}
		}()
	}
	for i := range 15 {
		addKey(t, file, fmt.Sprintf("sk-xx-traffic%d:madeUp%d", i, i), "t")
		w.poll()
	}
	close(done)
	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Errorf("%d requests with a standing key failed during reloads", n)
	}
	wantModels(t, srv, "sk-xx-traffic14:madeUp14", 200)
}

// --- client keys: order and audit ------------------------------------------

// verifierStub is a key verifier that accepts exactly the given bearers. What
// an earlier test taught the router's verdict cache is forgotten.
func verifierStub(t *testing.T, accept ...string) *stub {
	t.Helper()
	forget := func() {
		verifiedMu.Lock()
		verified = map[string]verdict{}
		verifiedMu.Unlock()
	}
	forget()
	t.Cleanup(forget)
	return newStub(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		for _, key := range accept {
			if r.Header.Get("Authorization") == "Bearer "+key {
				io.WriteString(w, `{"data":[]}`)
				return
			}
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
}

func TestKeySourceOrderAndAudit(t *testing.T) {
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	auditDir := t.TempDir()

	const (
		both       = "sk-xx-both:madeUpBoth" // static and key file
		plain      = "madeUpStaticWithoutColon"
		sharedOld  = "sk-xx-shared:madeUpStaticHalf" // same id, another secret
		sharedFile = "sk-xx-shared:madeUpFileHalf"
		inFile     = "sk-xx-file:madeUpInFile"
		relabelled = "sk-xx-label:madeUpRelabelled"
		unlabelled = "sk-xx-bare:madeUpBare"
		byVerifier = "sk-vv-only:madeUpVerifierOnly"
		fileIDElse = "sk-xx-file:madeUpKnownToVerifier"
	)
	writeKeys(t, file,
		fileKey("sk-xx-both", "madeUpBoth", "Both"),
		fileKey("sk-xx-shared", "madeUpFileHalf", "Shared"),
		fileKey("sk-xx-file", "madeUpInFile", "From the key file"),
		fileKey("sk-xx-label", "madeUpRelabelled", "Key file label"),
		fileKey("sk-xx-bare", "madeUpBare", ""))
	ver := verifierStub(t, byVerifier, fileIDElse)
	back := chatStub(t)
	writeTiers(t, path, back.URL, map[string]any{
		"client_api_keys":     []string{both, plain, sharedOld},
		"client_key_file":     file,
		"client_key_verifier": map[string]any{"base_url": ver.URL + "/v1"},
		"client_labels":       map[string]string{"sk-xx-label": "From client_labels"},
		"audit":               map[string]any{"dir": auditDir},
	})
	srv := serve(t, mustLoad(t, path))

	n := 0
	send := func(method, urlPath, bearer, body string, status int) map[string]any {
		t.Helper()
		if got, reply := call(t, method, srv.URL+urlPath, bearer, body); got != status {
			t.Errorf("%s %s with %q: status %d, want %d: %s", method, urlPath, bearer, got, status, reply)
		}
		n++
		return auditRecords(t, auditDir, n)[n-1]
	}
	for _, tc := range []struct {
		bearer, auth, key, label string
		hits                     int // verifier requests so far
	}{
		{both, "static", "sk-xx-both", "Both", 0},
		{plain, "static", "", "", 0},
		{sharedOld, "static", "sk-xx-shared", "Shared", 0},
		{sharedFile, "key_file", "sk-xx-shared", "Shared", 0},
		{inFile, "key_file", "sk-xx-file", "From the key file", 0},
		{relabelled, "key_file", "sk-xx-label", "From client_labels", 0},
		{unlabelled, "key_file", "sk-xx-bare", "", 0},
		{byVerifier, "verifier", "sk-vv-only", "", 1},
		// The key file says "not mine", not "forbidden": the verifier is asked.
		{fileIDElse, "verifier", "sk-xx-file", "From the key file", 2},
	} {
		rec := send(http.MethodGet, "/v1/models", tc.bearer, "", 200)
		if rec["auth"] != tc.auth {
			t.Errorf("%s: auth %v, want %s", tc.bearer, rec["auth"], tc.auth)
		}
		if tc.key != "" && rec["key"] != tc.key {
			t.Errorf("%s: key %v, want %s", tc.bearer, rec["key"], tc.key)
		}
		if label, _ := rec["label"].(string); label != tc.label {
			t.Errorf("%s: label %q, want %q", tc.bearer, label, tc.label)
		}
		if ver.count() != tc.hits {
			t.Errorf("%s: verifier asked %d times, want %d", tc.bearer, ver.count(), tc.hits)
		}
	}

	// A refusal names no source, and an empty bearer is not worth asking about.
	for _, tc := range []struct {
		bearer string
		hits   int
	}{{"sk-xx-file:madeUpWrong", 3}, {"", 3}, {bogusKey, 4}} {
		rec := send(http.MethodGet, "/v1/models", tc.bearer, "", 401)
		if _, ok := rec["auth"]; ok || rec["outcome"] != "denied" {
			t.Errorf("refusal of %q: %v", tc.bearer, rec)
		}
		if ver.count() != tc.hits {
			t.Errorf("%q: verifier asked %d times, want %d", tc.bearer, ver.count(), tc.hits)
		}
	}

	// Every route says who let the request in, whatever becomes of it.
	for _, r := range guardedRoutes {
		if rec := send(r.method, r.path, inFile, r.body, 200); rec["auth"] != "key_file" {
			t.Errorf("%s: auth %v", r.path, rec["auth"])
		}
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, "/v1/nothing", "", 404},
		{http.MethodPost, "/v1/chat/completions", `{"model":"nope"}`, 404},
		{http.MethodPost, "/v1/chat/completions", `not json`, 400},
	} {
		if rec := send(tc.method, tc.path, inFile, tc.body, tc.status); rec["auth"] != "key_file" {
			t.Errorf("%s %s: auth %v", tc.method, tc.path, rec["auth"])
		}
	}

	files, _ := filepath.Glob(filepath.Join(auditDir, "audit-*.jsonl"))
	for _, f := range files {
		text := readFile(t, f)
		for _, secret := range []string{"madeUpBoth", "madeUpStatic", "madeUpFileHalf", "madeUpInFile",
			"madeUpRelabelled", "madeUpBare", "madeUpVerifierOnly", "madeUpKnownToVerifier", "bogusbogus"} {
			if strings.Contains(text, secret) {
				t.Errorf("the audit log holds a secret (%s)", secret)
			}
		}
	}
}

// Once the verifier is removed, a key it used to accept is refused at once,
// whatever is still remembered about it.
func TestDroppedVerifierNoLongerAccepts(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeKeys(t, file, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))
	ver := verifierStub(t, lmKeyB)
	writeTiers(t, path, noBackend, map[string]any{
		"client_key_file":     file,
		"client_key_verifier": map[string]any{"base_url": ver.URL + "/v1"},
	})
	srv := serve(t, mustLoad(t, path))
	w := newWatcher(path)
	wantModels(t, srv, lmKeyB, 200)

	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	w.poll()
	wantModels(t, srv, lmKeyB, 401)
	wantModels(t, srv, lmKeyA, 200)
}

// --- client keys: config and file validation -------------------------------

func TestClientKeyFileMustBeAbsolute(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	// The files are there, so only the path itself can be at fault.
	if err := os.Mkdir("~", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"keys.json", "~/keys.json", "~keys.json"} {
		writeKeys(t, f, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))
	}
	path := filepath.Join(cwd, "tiers.json")
	for _, f := range []string{"keys.json", "./keys.json", "~/keys.json", "~keys.json",
		"../" + filepath.Base(cwd) + "/keys.json"} {
		for _, static := range [][]string{nil, {testKey}} {
			settings := map[string]any{"client_key_file": f}
			if static != nil {
				settings["client_api_keys"] = static
			}
			writeTiers(t, path, noBackend, settings)
			if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "client_key_file") {
				t.Errorf("client_key_file %q (static %v): %v", f, static, err)
			}
		}
	}
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": filepath.Join(cwd, "keys.json")})
	mustLoad(t, path)
}

func TestKeyFileFormat(t *testing.T) {
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})

	h := sha512b64(lmSecretA)
	sized := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	wrap := func(entry string) string { return `{"version":1,"keys":[` + entry + `]}` }
	withID := func(id string) string { return wrap(`{"id":"` + id + `","sha512":"` + h + `"}`) }
	withHash := func(hash string) string { return wrap(`{"id":"a","sha512":"` + hash + `"}`) }
	whole := `{"id":"a","sha512":"` + h + `","label":"l","created":"2026-06-26T08:31:23Z","source":"lmstudio-import"}`

	for name, body := range map[string]string{
		"every field":          wrap(whole),
		"required fields only": withID("a"),
		"no keys":              `{"version":1,"keys":[]}`,
		"id of 64":             withID(strings.Repeat("a", 64)),
		"id with _ and -":      withID("A_b-9"),
		"created with offset":  wrap(`{"id":"a","sha512":"` + h + `","created":"2026-06-26T08:31:23-04:00"}`),
	} {
		writeRaw(t, file, body)
		if _, err := loadConfig(path); err != nil {
			t.Errorf("%s should load: %v", name, err)
		}
	}
	for name, body := range map[string]string{
		"unknown top field":   `{"version":1,"keys":[],"comment":"x"}`,
		"unknown entry field": wrap(`{"id":"a","sha512":"` + h + `","secret":"x"}`),
		"version 0":           `{"version":0,"keys":[]}`,
		"version 2":           `{"version":2,"keys":[]}`,
		"no version":          `{"keys":[]}`,
		"version as text":     `{"version":"1","keys":[]}`,
		"not JSON":            `not json`,
		"empty file":          ``,
		"no id":               wrap(`{"sha512":"` + h + `"}`),
		"empty id":            withID(""),
		"id with colon":       withID("a:b"),
		"id starting -":       withID("-a"),
		"id starting _":       withID("_a"),
		"id with space":       withID("a b"),
		"id of 65":            withID(strings.Repeat("a", 65)),
		"duplicate id":        wrap(whole + "," + whole),
		"no hash":             wrap(`{"id":"a"}`),
		"hash not base64":     withHash("!!!!"),
		"hash of 32 bytes":    withHash(sized(32)),
		"hash of 65 bytes":    withHash(sized(65)),
		"hash unpadded":       withHash(strings.TrimRight(h, "=")),
		"created not a time":  wrap(`{"id":"a","sha512":"` + h + `","created":"yesterday"}`),
	} {
		writeRaw(t, file, body)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "client_key_file") {
			t.Errorf("%s should be refused: %v", name, err)
		} else if strings.Contains(err.Error(), h[:16]) {
			t.Errorf("%s: the error quotes the hash: %v", name, err)
		}
	}
}

// A key pasted where a field name belongs must not be quoted back: the error
// goes to the router's log, and to the terminal of whoever runs `keys`.
func TestKeyFileUnknownFieldIsNotNamed(t *testing.T) {
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	for name, body := range map[string]string{
		"top level": `{"version":1,"keys":[],"` + lmKeyA + `":1}`,
		"in an entry": `{"version":1,"keys":[{"id":"a","sha512":"` + sha512b64(lmSecretA) +
			`","` + lmKeyA + `":1}]}`,
	} {
		writeRaw(t, file, body)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: should be refused as an unknown field: %v", name, err)
			continue
		}
		_, stdout, stderr := keysCLI("", "list", "--file", file)
		for _, said := range []string{err.Error(), stdout, stderr} {
			if strings.Contains(said, lmSecretA) {
				t.Errorf("%s: the secret is quoted: %q", name, said)
			}
		}
	}
}

func TestKeyFilePermissionsWarn(t *testing.T) {
	logged := captureLog(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeKeys(t, file, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	for mode, warn := range map[os.FileMode]bool{
		0o600: false, 0o400: false,
		0o644: true, 0o640: true, 0o604: true, 0o620: true, 0o601: true,
	} {
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
		logged.reset()
		c := mustLoad(t, path) // never refused
		got := logged.String()
		if warned := strings.Contains(got, "WARNING") && strings.Contains(got, file); warned != warn {
			t.Errorf("mode %04o: warned=%v, want %v: %q", mode, warned, warn, got)
		}
		wantModels(t, serve(t, c), lmKeyA, 200)
	}
}

// --- client keys: never open by mistake ------------------------------------

func TestKeyFileNeverMeansOpen(t *testing.T) {
	for name, entries := range map[string][]map[string]any{
		"one key": {fileKey("sk-lm-"+lmIDA, lmSecretA, "")},
		"no keys": nil,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
			writeKeys(t, file, entries...)
			back := chatStub(t)
			writeTiers(t, path, back.URL, map[string]any{"client_key_file": file})
			srv := serve(t, mustLoad(t, path))
			for _, bearer := range []string{"", bogusKey, testKey, "bogus", ":", "sk-lm-" + lmIDA + ":",
				"sk-lm-" + lmIDA, lmKeyB} {
				wantEverywhere(t, srv, bearer, 401)
			}
			if back.count() != 0 {
				t.Errorf("%d refused requests reached the backend", back.count())
			}
			if entries != nil {
				wantEverywhere(t, srv, lmKeyA, 200)
			} else {
				wantEverywhere(t, srv, lmKeyA, 401)
			}
		})
	}
}

func TestNoCredentialsIsALoadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tiers.json")
	for name, settings := range map[string]map[string]any{
		"nothing":      nil,
		"flag false":   {"allow_unauthenticated": false},
		"labels only":  {"client_labels": map[string]string{"sk-xx-a": "a"}},
		"null setting": {"client_key_verifier": nil, "client_api_keys": nil},
	} {
		writeTiers(t, path, noBackend, settings)
		_, err := loadConfig(path)
		if err == nil {
			t.Errorf("%s: loaded", name)
			continue
		}
		for _, setting := range []string{"client_api_key", "client_api_key_env", "client_api_keys",
			"client_key_file", "client_key_verifier", "allow_unauthenticated"} {
			if !strings.Contains(err.Error(), setting) {
				t.Errorf("%s: the error does not name %s: %v", name, setting, err)
			}
		}
	}
}

// Empty credential settings must never leave the router open: the config is
// refused, or it loads and lets in only what another source accepts.
func TestEmptyCredentialsNeverOpen(t *testing.T) {
	captureLog(t)
	const unset, empty = "LLM_ROUTER_TEST_UNSET_KEY", "LLM_ROUTER_TEST_EMPTY_KEY"
	t.Setenv(unset, "x")
	os.Unsetenv(unset) // t.Setenv restores whatever was there
	t.Setenv(empty, "")

	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeKeys(t, file, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))

	for name, settings := range map[string]map[string]any{
		"empty list":       {"client_api_keys": []string{}},
		"list of nothing":  {"client_api_keys": []string{""}},
		"two nothings":     {"client_api_keys": []string{"", ""}},
		"empty single key": {"client_api_key": ""},
		"empty env name":   {"client_api_key_env": ""},
		"unset variable":   {"client_api_key_env": unset},
		"empty variable":   {"client_api_key_env": empty},
		"empty key file":   {"client_key_file": ""},
		"empty verifier":   {"client_key_verifier": map[string]any{}},
	} {
		for _, withFile := range []bool{false, true} {
			if withFile && name == "empty key file" {
				continue
			}
			t.Run(fmt.Sprintf("%s, key file %v", name, withFile), func(t *testing.T) {
				all := map[string]any{}
				for k, v := range settings {
					all[k] = v
				}
				if withFile {
					all["client_key_file"] = file
				}
				writeTiers(t, path, chatStub(t).URL, all)
				c, err := loadConfig(path)
				if err != nil {
					if withFile {
						t.Fatalf("an empty setting beside a key file: %v", err)
					}
					return
				}
				srv := serve(t, c)
				for _, bearer := range []string{"", bogusKey, testKey} {
					wantEverywhere(t, srv, bearer, 401)
				}
				if withFile {
					wantModels(t, srv, lmKeyA, 200)
				}
			})
		}
	}

	t.Run("nothing beside a real key", func(t *testing.T) {
		writeTiers(t, path, chatStub(t).URL, map[string]any{"client_api_keys": []string{"", testKey}})
		srv := serve(t, mustLoad(t, path))
		wantEverywhere(t, srv, "", 401)
		wantEverywhere(t, srv, testKey, 200)
	})
	t.Run("a set variable", func(t *testing.T) {
		t.Setenv(unset, "made-up-env-key")
		writeTiers(t, path, chatStub(t).URL, map[string]any{"client_api_key_env": unset})
		srv := serve(t, mustLoad(t, path))
		wantEverywhere(t, srv, "", 401)
		wantEverywhere(t, srv, "made-up-env-key", 200)
	})
}

func TestReloadWithoutCredentialsIsRefused(t *testing.T) {
	logged := captureLog(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeKeys(t, file, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))
	w := newWatcher(path)
	live := current.Load()

	writeTiers(t, path, noBackend, nil)
	w.poll()
	if current.Load() != live || !strings.Contains(logged.String(), "reload REFUSED") {
		t.Errorf("not refused: %q", logged.String())
	}
	wantModels(t, srv, lmKeyA, 200)
	wantModels(t, srv, "", 401)
}

// A Config that never went through loadConfig has no flag and no sources.
func TestBareConfigRejectsEverything(t *testing.T) {
	const unset = "LLM_ROUTER_TEST_UNSET_KEY"
	t.Setenv(unset, "x")
	os.Unsetenv(unset)
	for name, set := range map[string]func(*Config){
		"nothing":         func(*Config) {},
		"empty list":      func(c *Config) { c.ClientAPIKeys = []string{} },
		"list of nothing": func(c *Config) { c.ClientAPIKeys = []string{""} },
		"unset variable":  func(c *Config) { c.ClientAPIKeyEnv = unset },
		"path, not read":  func(c *Config) { c.ClientKeyFile = "/nowhere/keys.json" },
	} {
		t.Run(name, func(t *testing.T) {
			back := chatStub(t)
			c := &Config{Tiers: map[string]Tier{"fast": {BaseURL: back.URL + "/v1", Model: "m"}}}
			set(c)
			srv := serve(t, c)
			for _, bearer := range []string{"", bogusKey, testKey} {
				wantEverywhere(t, srv, bearer, 401)
			}
			if back.count() != 0 {
				t.Errorf("refused requests reached the backend")
			}
		})
	}
}

// --- client keys: open mode ------------------------------------------------

func TestOpenMode(t *testing.T) {
	logged := captureLog(t)
	path := filepath.Join(t.TempDir(), "tiers.json")
	auditDir := t.TempDir()
	back := chatStub(t)
	open := map[string]any{"allow_unauthenticated": true, "audit": map[string]any{"dir": auditDir}}
	writeTiers(t, path, back.URL, open)
	c := mustLoad(t, path)
	if n := strings.Count(logged.String(), openWarning); n != 1 {
		t.Errorf("startup warned %d times: %q", n, logged.String())
	}
	srv := serve(t, c)

	n := 0
	for _, bearer := range []string{"", "anything", bogusKey} {
		for _, r := range guardedRoutes {
			if got, body := call(t, r.method, srv.URL+r.path, bearer, r.body); got != 200 {
				t.Errorf("%s with %q: %d %s", r.path, bearer, got, body)
			}
			n++
			if rec := auditRecords(t, auditDir, n)[n-1]; rec["auth"] != "open" {
				t.Errorf("%s with %q: auth %v", r.path, bearer, rec["auth"])
			}
		}
	}

	w := newWatcher(path)
	logged.reset()
	open["client_labels"] = map[string]string{"sk-xx-a": "a"}
	writeTiers(t, path, back.URL, open)
	w.poll()
	if !strings.Contains(logged.String(), openWarning) {
		t.Errorf("the reload did not warn: %q", logged.String())
	}
}

func TestOpenModeRefusesCredentials(t *testing.T) {
	logged := captureLog(t)
	const env = "LLM_ROUTER_TEST_KEY"
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeKeys(t, file, fileKey("sk-lm-"+lmIDA, lmSecretA, ""))

	for _, tc := range []struct {
		setting string
		value   any
		env     string
	}{
		{"client_api_key", testKey, ""},
		{"client_api_key_env", env, "made-up-env-key"},
		{"client_api_key_env", env, ""},
		{"client_api_keys", []string{testKey}, ""},
		{"client_key_file", file, ""},
		{"client_key_verifier", map[string]any{"base_url": noBackend + "/v1"}, ""},
	} {
		t.Setenv(env, tc.env)
		writeTiers(t, path, noBackend, map[string]any{tc.setting: tc.value, "allow_unauthenticated": true})
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "allow_unauthenticated") ||
			!strings.Contains(err.Error(), tc.setting) {
			t.Errorf("the flag beside %s: %v", tc.setting, err)
		}
		writeTiers(t, path, noBackend, map[string]any{tc.setting: tc.value, "allow_unauthenticated": false})
		if _, err := loadConfig(path); err != nil {
			t.Errorf("%s with the flag false: %v", tc.setting, err)
		}
	}

	// A flag left in, or slipped in, never turns the keys off.
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file})
	srv := serve(t, mustLoad(t, path))
	w := newWatcher(path)
	logged.reset()
	writeTiers(t, path, noBackend, map[string]any{"client_key_file": file, "allow_unauthenticated": true})
	w.poll()
	if !strings.Contains(logged.String(), "reload REFUSED") {
		t.Errorf("not refused: %q", logged.String())
	}
	wantModels(t, srv, "", 401)
	wantModels(t, srv, lmKeyA, 200)
}

// --- client keys: the example config ---------------------------------------

func TestExampleConfigLoads(t *testing.T) {
	// As shipped, the only thing wrong with it is that the key file it names
	// is a placeholder.
	if _, err := loadConfig("tiers.example.json"); !errors.Is(err, os.ErrNotExist) ||
		!strings.Contains(err.Error(), "client_key_file") {
		t.Errorf("as shipped: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(readFile(t, "tiers.example.json")), &cfg); err != nil {
		t.Fatal(err)
	}
	if p, _ := cfg["client_key_file"].(string); !filepath.IsAbs(p) {
		t.Errorf("client_key_file placeholder %q is not absolute", p)
	}
	// A placeholder key is a public string: the router must not accept one.
	for _, static := range []string{"client_api_key", "client_api_keys"} {
		if _, ok := cfg[static]; ok {
			t.Errorf("the example config ships a %s", static)
		}
	}
	dir := t.TempDir()
	file, path := filepath.Join(dir, "keys.json"), filepath.Join(dir, "tiers.json")
	writeKeys(t, file)
	cfg["client_key_file"] = file
	writeJSON(t, path, cfg)
	mustLoad(t, path)
}
