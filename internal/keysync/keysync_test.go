package keysync

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agentcrypto "github.com/TheLion/proxmoxvue-agent/internal/crypto"
	"github.com/TheLion/proxmoxvue-agent/internal/config"
	"github.com/TheLion/proxmoxvue-agent/internal/supabase"
)

// fakeBackend stubs the two Supabase endpoints that
// UploadPublicKey/RotateKey hit through a real *supabase.Client:
// the auth-refresh POST and the clusters PATCH. Captures the PATCH
// request so the test can assert on the wire-level payload.
type fakeBackend struct {
	patchStatus int

	mu             sync.Mutex
	patchCount     int
	lastPatchPath  string
	lastPatchQuery string
	lastPatchBody  map[string]any
	authCount      int
}

// newFakeBackend spins up an httptest.Server that mimics the bits of
// Supabase the keysync helpers use, and returns a real *supabase.Client
// pointed at it. patchStatus controls the PATCH response (e.g. 204 for
// the happy path, 500 for the upload-failure path).
func newFakeBackend(t *testing.T, patchStatus int) (*supabase.Client, *fakeBackend) {
	t.Helper()
	b := &fakeBackend{patchStatus: patchStatus}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/auth/v1/token"):
			b.mu.Lock()
			b.authCount++
			b.mu.Unlock()
			// access_token + refresh_token must both be non-empty and
			// expires_in must exceed refreshSkew (30s) — see client.go.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-jwt","refresh_token":"rotated-refresh","expires_in":3600,"token_type":"bearer"}`))
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/rest/v1/clusters"):
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			b.mu.Lock()
			b.patchCount++
			b.lastPatchPath = r.URL.Path
			b.lastPatchQuery = r.URL.RawQuery
			b.lastPatchBody = body
			b.mu.Unlock()
			if b.patchStatus >= 200 && b.patchStatus < 300 {
				w.WriteHeader(b.patchStatus)
				return
			}
			w.WriteHeader(b.patchStatus)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
		default:
			t.Errorf("fakeBackend: unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	sb, err := supabase.New(srv.URL, "test-pub-key", "", "initial-refresh", func(string) error { return nil })
	if err != nil {
		t.Fatalf("supabase.New: %v", err)
	}
	return sb, b
}

func TestEnsurePrivateKey_GeneratesAndSavesWhenEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	cfg := &config.File{}

	key, generated, err := EnsurePrivateKey(cfg, path)
	if err != nil {
		t.Fatalf("EnsurePrivateKey: %v", err)
	}
	if !generated {
		t.Fatalf("generated=false, want true on empty config")
	}
	if key == "" {
		t.Fatalf("key empty")
	}
	if cfg.Supabase.PrivateKey != key {
		t.Errorf("cfg.Supabase.PrivateKey=%q, want %q", cfg.Supabase.PrivateKey, key)
	}

	// Returned key must be a real, usable X25519 private key.
	privBytes, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		t.Fatalf("decode returned key: %v", err)
	}
	if _, err := agentcrypto.PublicKeyFromPrivate(privBytes); err != nil {
		t.Errorf("returned key is not a valid X25519 private key: %v", err)
	}

	// Config file is persisted and round-trips through Load.
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loaded.Supabase.PrivateKey != key {
		t.Errorf("loaded.PrivateKey=%q, want %q", loaded.Supabase.PrivateKey, key)
	}
}

func TestEnsurePrivateKey_NoOpWhenPresent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")

	// Use a realistic-shaped value so a future "validate before
	// returning"-style change can't silently let this pass.
	privBytes, _, err := agentcrypto.GenerateKeypair()
	if err != nil {
		t.Fatalf("GenerateKeypair: %v", err)
	}
	preset := base64.StdEncoding.EncodeToString(privBytes)
	cfg := &config.File{}
	cfg.Supabase.PrivateKey = preset

	key, generated, err := EnsurePrivateKey(cfg, path)
	if err != nil {
		t.Fatalf("EnsurePrivateKey: %v", err)
	}
	if generated {
		t.Errorf("generated=true on existing key, want false")
	}
	if key != preset {
		t.Errorf("key=%q, want preset %q", key, preset)
	}
	if cfg.Supabase.PrivateKey != preset {
		t.Errorf("cfg.Supabase.PrivateKey mutated to %q, want preset %q", cfg.Supabase.PrivateKey, preset)
	}

	// Direct no-op proof: config file must NOT exist — Save was never
	// called. This survives refactors that the indirect "unwritable
	// path" check would have missed.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file %s exists after no-op call (err=%v); Save must not run when key is present", path, err)
	}
}

func TestUploadPublicKey_Success(t *testing.T) {
	sb, backend := newFakeBackend(t, http.StatusNoContent)

	privBytes, pubBytes, err := agentcrypto.GenerateKeypair()
	if err != nil {
		t.Fatalf("GenerateKeypair: %v", err)
	}
	privB64 := base64.StdEncoding.EncodeToString(privBytes)

	if err := UploadPublicKey(context.Background(), sb, "cluster-123", privB64); err != nil {
		t.Fatalf("UploadPublicKey: %v", err)
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.patchCount != 1 {
		t.Errorf("patchCount=%d, want 1", backend.patchCount)
	}
	if !strings.Contains(backend.lastPatchQuery, "id=eq.cluster-123") {
		t.Errorf("query=%q, want id=eq.cluster-123", backend.lastPatchQuery)
	}
	gotKey, _ := backend.lastPatchBody["public_key"].(string)
	if !strings.HasPrefix(gotKey, `\x`) {
		t.Fatalf("public_key=%q, want bytea \\x... prefix", gotKey)
	}
	gotBytes, err := hex.DecodeString(gotKey[2:])
	if err != nil {
		t.Fatalf("hex.Decode public_key: %v", err)
	}
	// Derive the expected pubkey via the same primitive UploadPublicKey
	// uses, rather than hardcoding bytes — that locks the bytea encoding
	// while staying tune-till-it-fits-free.
	expected, err := agentcrypto.PublicKeyFromPrivate(privBytes)
	if err != nil {
		t.Fatalf("PublicKeyFromPrivate: %v", err)
	}
	if string(gotBytes) != string(expected) {
		t.Errorf("public_key bytes mismatch:\n got=%x\nwant=%x", gotBytes, expected)
	}
	// Sanity: GenerateKeypair's pubBytes should match the derived one.
	if string(pubBytes) != string(expected) {
		t.Errorf("GenerateKeypair pubBytes diverges from PublicKeyFromPrivate")
	}
}

func TestUploadPublicKey_RejectsBadBase64(t *testing.T) {
	// sb is intentionally nil: UploadPublicKey must fail on the base64
	// decode before it ever touches the client.
	err := UploadPublicKey(context.Background(), nil, "cluster-123", "!!!not-base64!!!")
	if err == nil {
		t.Fatalf("UploadPublicKey: nil error on bad base64")
	}
	if !strings.Contains(err.Error(), "decode private key") {
		t.Errorf("err=%q, want substring %q", err.Error(), "decode private key")
	}
}

func TestUploadPublicKey_RejectsWrongKeyLength(t *testing.T) {
	// Valid base64 but not a valid X25519 private key length.
	bogus := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4, 5})
	err := UploadPublicKey(context.Background(), nil, "cluster-123", bogus)
	if err == nil {
		t.Fatalf("UploadPublicKey: nil error on wrong-length key")
	}
	if !strings.Contains(err.Error(), "derive public key") {
		t.Errorf("err=%q, want substring %q", err.Error(), "derive public key")
	}
}

func TestRotateKey_OverwritesAndUploads(t *testing.T) {
	sb, backend := newFakeBackend(t, http.StatusNoContent)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")

	oldPriv, _, err := agentcrypto.GenerateKeypair()
	if err != nil {
		t.Fatalf("GenerateKeypair (old): %v", err)
	}
	oldB64 := base64.StdEncoding.EncodeToString(oldPriv)
	cfg := &config.File{}
	cfg.Supabase.ClusterID = "cluster-abc"
	cfg.Supabase.PrivateKey = oldB64

	newKey, err := RotateKey(context.Background(), cfg, path, sb)
	if err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	if newKey == "" {
		t.Fatalf("returned key empty")
	}
	if newKey == oldB64 {
		t.Errorf("returned key equals old key; rotate must overwrite")
	}
	if cfg.Supabase.PrivateKey != newKey {
		t.Errorf("cfg.Supabase.PrivateKey=%q, want %q", cfg.Supabase.PrivateKey, newKey)
	}

	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loaded.Supabase.PrivateKey != newKey {
		t.Errorf("on-disk PrivateKey=%q, want %q", loaded.Supabase.PrivateKey, newKey)
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.patchCount != 1 {
		t.Errorf("patchCount=%d, want 1", backend.patchCount)
	}
	if !strings.Contains(backend.lastPatchQuery, "id=eq.cluster-abc") {
		t.Errorf("query=%q, want id=eq.cluster-abc", backend.lastPatchQuery)
	}
	gotKey, _ := backend.lastPatchBody["public_key"].(string)
	if !strings.HasPrefix(gotKey, `\x`) {
		t.Fatalf("public_key=%q, want bytea \\x... prefix", gotKey)
	}
	gotBytes, err := hex.DecodeString(gotKey[2:])
	if err != nil {
		t.Fatalf("hex.Decode public_key: %v", err)
	}
	newPriv, err := base64.StdEncoding.DecodeString(newKey)
	if err != nil {
		t.Fatalf("decode newKey: %v", err)
	}
	expected, err := agentcrypto.PublicKeyFromPrivate(newPriv)
	if err != nil {
		t.Fatalf("PublicKeyFromPrivate(newKey): %v", err)
	}
	if string(gotBytes) != string(expected) {
		t.Errorf("uploaded public_key does not match derived pubkey of new private key")
	}
}

func TestRotateKey_PersistsKeyEvenIfUploadFails(t *testing.T) {
	// Regression guard: Save must happen before Upload (keysync.go:67-72)
	// so a transient backend 5xx doesn't leave the agent without a
	// private key on disk.
	sb, backend := newFakeBackend(t, http.StatusInternalServerError)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")

	oldPriv, _, err := agentcrypto.GenerateKeypair()
	if err != nil {
		t.Fatalf("GenerateKeypair (old): %v", err)
	}
	oldB64 := base64.StdEncoding.EncodeToString(oldPriv)
	cfg := &config.File{}
	cfg.Supabase.ClusterID = "cluster-xyz"
	cfg.Supabase.PrivateKey = oldB64

	newKey, err := RotateKey(context.Background(), cfg, path, sb)
	if err == nil {
		t.Fatalf("RotateKey: nil error on upload 500")
	}
	if !strings.Contains(err.Error(), "upload rotated public key") {
		t.Errorf("err=%q, want substring %q", err.Error(), "upload rotated public key")
	}
	if newKey == "" || newKey == oldB64 {
		t.Errorf("newKey=%q (oldB64=%q); RotateKey must return the freshly generated key even on upload failure", newKey, oldB64)
	}
	if cfg.Supabase.PrivateKey != newKey {
		t.Errorf("in-memory cfg.Supabase.PrivateKey=%q, want %q (must not be rolled back on upload error)", cfg.Supabase.PrivateKey, newKey)
	}

	loaded, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loaded.Supabase.PrivateKey != newKey {
		t.Errorf("on-disk PrivateKey=%q, want %q — Save must run before Upload so the key survives a failed upload", loaded.Supabase.PrivateKey, newKey)
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.patchCount != 1 {
		t.Errorf("patchCount=%d, want 1 (upload was attempted)", backend.patchCount)
	}
}
