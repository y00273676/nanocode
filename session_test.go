package main

import (
	"bytes"
	"crypto/aes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type reverseSessionCodec struct{}

func (reverseSessionCodec) Encode(payload string) (string, error) { return reverseString(payload), nil }
func (reverseSessionCodec) Decode(payload string) (string, error) { return reverseString(payload), nil }

func reverseString(value string) string {
	runes := []rune(value)
	for left, right := 0, len(runes)-1; left < right; left, right = left+1, right-1 {
		runes[left], runes[right] = runes[right], runes[left]
	}
	return string(runes)
}

func mustSessionStore(t *testing.T, config SessionStoreConfig) *SessionStore {
	t.Helper()
	store, err := NewSessionStoreWithConfig(config)
	if err != nil {
		t.Fatalf("NewSessionStoreWithConfig(): %v", err)
	}
	return store
}

func mustWriteSessionFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := SafeWrite(path, content); err != nil {
		t.Fatalf("writing session fixture: %v", err)
	}
}

func TestSessionStateFromMapRejectsInvalidContainers(t *testing.T) {
	tests := []struct {
		name string
		data map[string]any
	}{
		{name: "messages object", data: map[string]any{"messages": map[string]any{}}},
		{name: "message scalar", data: map[string]any{"messages": []any{map[string]any{"role": "user"}, 1}}},
		{name: "plan list", data: map[string]any{"plan_state": []any{}}},
		{name: "steps object", data: map[string]any{"plan_state": map[string]any{"steps": map[string]any{}}}},
		{name: "step scalar", data: map[string]any{"plan_state": map[string]any{"steps": []any{map[string]any{}, 1}}}},
		{name: "metadata list", data: map[string]any{"metadata": []any{}}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := SessionStateFromMap(test.data); err == nil {
				t.Fatal("SessionStateFromMap() error = nil, want validation error")
			}
		})
	}
}

func TestSessionStateNormalizesLegacyFields(t *testing.T) {
	state, err := SessionStateFromMap(map[string]any{
		"messages": nil,
		"plan_state": map[string]any{
			"status": "unknown",
			"steps": []any{
				map[string]any{"text": "keep", "status": "active"},
				map[string]any{"text": "normalize", "status": "unknown"},
				map[string]any{"text": ""},
			},
			"reason": "manual",
		},
		"metadata": nil,
	})
	if err != nil {
		t.Fatalf("SessionStateFromMap(): %v", err)
	}
	wantPlan := PlanState{
		Status: "abandoned",
		Steps: []PlanStep{
			{Text: "keep", Status: "active"},
			{Text: "normalize", Status: "pending"},
		},
		Reason: "manual",
	}
	if len(state.Messages) != 0 || !reflect.DeepEqual(state.PlanState, wantPlan) || len(state.Metadata) != 0 {
		t.Fatalf("SessionStateFromMap() = %#v, want normalized defaults and plan", state)
	}
}

func TestSessionStoreLoadsPythonPlaintextSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	fixture := `{
  "messages": [
    {
      "role": "user",
      "content": "你好"
    }
  ],
  "plan_state": {
    "status": "active",
    "steps": [
      {
        "text": "finish",
        "status": "active"
      }
    ],
    "reason": "in progress"
  },
  "metadata": {
    "api_requests": 1
  }
}`
	mustWriteSessionFixture(t, path, fixture)
	store, err := NewSessionStore(path)
	if err != nil {
		t.Fatalf("NewSessionStore(): %v", err)
	}

	state, err := store.Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if state == nil || state.Messages[0]["content"] != "你好" || state.PlanState.Status != "active" {
		t.Fatalf("Load() = %#v, want Python fixture", state)
	}
	if state.Metadata["api_requests"].(json.Number).String() != "1" {
		t.Fatalf("metadata api_requests = %#v, want 1", state.Metadata["api_requests"])
	}
	if err := store.Checkpoint(*state); err != nil {
		t.Fatalf("Checkpoint() after Python load: %v", err)
	}
}

func TestSessionStoreRoundTripAndPermissions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "nested", "session.json")
	store, err := NewSessionStore(path)
	if err != nil {
		t.Fatalf("NewSessionStore(): %v", err)
	}
	messages := []map[string]any{
		{"role": "user", "content": "你好 <safe>"},
		{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "world"}}},
	}
	plan := PlanState{Status: "active", Steps: []PlanStep{{Text: "finish", Status: "active"}}, Reason: "in progress"}
	metadata := map[string]any{"metrics": map[string]any{"api_requests": 1}, "label": "demo"}
	if err := store.Save(messages, plan, metadata); err != nil {
		t.Fatalf("Save(): %v", err)
	}

	raw, err := SafeRead(store.Path)
	if err != nil {
		t.Fatalf("SafeRead(): %v", err)
	}
	if !strings.Contains(raw, "你好 <safe>") || strings.Contains(raw, "\\u4f60") || strings.Contains(raw, "\\u003c") {
		t.Fatalf("persisted session unexpectedly escaped: %s", raw)
	}
	state, err := store.Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if state == nil || !reflect.DeepEqual(state.Messages, messages) || !reflect.DeepEqual(state.PlanState, plan) {
		t.Fatalf("Load() = %#v, want round-trip state", state)
	}
	if state.Metadata["label"] != "demo" {
		t.Fatalf("metadata = %#v, want label", state.Metadata)
	}
	for _, item := range []struct {
		path string
		mode os.FileMode
	}{{path: filepath.Dir(store.Path), mode: 0o700}, {path: store.Path, mode: 0o600}, {path: store.Path + ".lock", mode: 0o600}} {
		info, err := os.Stat(item.path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", item.path, err)
		}
		if got := info.Mode().Perm(); got != item.mode {
			t.Fatalf("mode(%s) = %o, want %o", item.path, got, item.mode)
		}
	}
}

func TestSessionStoreRejectsCorruption(t *testing.T) {
	tests := []struct {
		name    string
		payload string
	}{
		{name: "malformed", payload: `{"messages":`},
		{name: "trailing json", payload: `{} {}`},
		{name: "null root", payload: `null`},
		{name: "list root", payload: `[]`},
		{name: "invalid messages", payload: `{"messages":1}`},
		{name: "invalid plan", payload: `{"plan_state":[]}`},
		{name: "invalid metadata", payload: `{"metadata":1}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.json")
			mustWriteSessionFixture(t, path, test.payload)
			store, err := NewSessionStore(path)
			if err != nil {
				t.Fatalf("NewSessionStore(): %v", err)
			}
			state, err := store.Load()
			if err != nil || state != nil {
				t.Fatalf("Load() = (%#v, %v), want (nil, nil)", state, err)
			}
		})
	}
}

func TestSessionStoreDetectsRevisionConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	seed, _ := NewSessionStore(path)
	if err := seed.Save(nil, NewPlanState()); err != nil {
		t.Fatalf("seed Save(): %v", err)
	}
	first, _ := NewSessionStore(path)
	second, _ := NewSessionStore(path)
	if state, err := first.Load(); err != nil || state == nil {
		t.Fatalf("first Load() = (%#v, %v)", state, err)
	}
	if state, err := second.Load(); err != nil || state == nil {
		t.Fatalf("second Load() = (%#v, %v)", state, err)
	}
	if err := first.Save([]map[string]any{{"role": "user", "content": "first"}}, NewPlanState()); err != nil {
		t.Fatalf("first Save(): %v", err)
	}
	err := second.Save([]map[string]any{{"role": "user", "content": "second"}}, NewPlanState())
	var conflict *SessionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("second Save() error = %v, want SessionConflictError", err)
	}
}

func TestSessionStoreExpiryAndClear(t *testing.T) {
	now := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "session.json")
	store := mustSessionStore(t, SessionStoreConfig{Path: path, MaxAge: time.Hour, Clock: func() time.Time { return now }})
	if err := store.Save(nil, NewPlanState()); err != nil {
		t.Fatalf("Save(): %v", err)
	}
	old := now.Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("Chtimes(): %v", err)
	}
	state, err := store.Load()
	if err != nil || state != nil {
		t.Fatalf("Load() = (%#v, %v), want expired session", state, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired session Stat() error = %v, want not exist", err)
	}
	if err := store.Clear(); err != nil {
		t.Fatalf("Clear() missing session: %v", err)
	}
}

func TestSessionCheckpointFailurePreservesPreviousFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.json")
	store, _ := NewSessionStore(path)
	if err := store.Save([]map[string]any{{"role": "user", "content": "old"}}, NewPlanState()); err != nil {
		t.Fatalf("initial Save(): %v", err)
	}
	before, _ := SafeRead(path)
	store.write = func(string, string) error { return errors.New("disk full") }
	err := store.Save([]map[string]any{{"role": "user", "content": "new"}}, NewPlanState())
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Save() error = %v, want disk full", err)
	}
	after, _ := SafeRead(path)
	if after != before {
		t.Fatal("failed checkpoint changed previous session")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir(): %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".nanocode-session-") {
			t.Fatalf("temporary checkpoint was not cleaned: %s", entry.Name())
		}
	}
}

func TestSessionStoreInjectedCodec(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	store := mustSessionStore(t, SessionStoreConfig{Path: path, Codec: reverseSessionCodec{}})
	if err := store.Save([]map[string]any{{"role": "user", "content": "sensitive marker"}}, NewPlanState()); err != nil {
		t.Fatalf("Save(): %v", err)
	}
	raw, _ := SafeRead(path)
	if strings.Contains(raw, "sensitive marker") {
		t.Fatal("injected codec left plaintext marker at rest")
	}
	state, err := store.Load()
	if err != nil || state == nil || state.Messages[0]["content"] != "sensitive marker" {
		t.Fatalf("Load() = (%#v, %v), want decoded state", state, err)
	}
}

const (
	fernetTestKey            = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	fernetTestPayload        = "cross-language fernét payload"
	fernetPythonToken        = "gAAAAABlU_EAAAECAwQFBgcICQoLDA0OD8tf-8zEeIi-ttCXNFPTgRdzGAamtvy6pQzrl93ou06NA_73glxjAGOj7ADTt7jR0W2E7LQsKafpwa_ukUTKOcE="
	fernetPythonSessionToken = "gAAAAABlU_EBEBESExQVFhcYGRobHB0eH_UvGEZq5PuBpKUwoZQ_jkx3Z7q0OTH0E6XICNfkH-tHf3N8Or9o-wCN69tqthKRZhe_iNrMNIOOOrucbmLxKF8tKx_EAPsB39eIjXLA3hO3mu_yQQ-Vjxd6ymVj-WwDaViGeQRqHCTonAhbc0o17buFSI75wDF8fYnfXNdP46Lc"
)

func TestFernetSessionCodecPythonCompatibility(t *testing.T) {
	codec, err := NewFernetSessionCodec(fernetTestKey)
	if err != nil {
		t.Fatalf("NewFernetSessionCodec(): %v", err)
	}

	// 此 token 由 Python cryptography.fernet.Fernet 使用固定时间和 IV 生成。
	decoded, err := codec.Decode(fernetPythonToken)
	if err != nil || decoded != fernetTestPayload {
		t.Fatalf("Decode(Python token) = (%q, %v), want (%q, nil)", decoded, err, fernetTestPayload)
	}

	iv := make([]byte, 16)
	for index := range iv {
		iv[index] = byte(index)
	}
	fixed, err := newFernetSessionCodec(fernetTestKey, func() time.Time {
		return time.Unix(1_700_000_000, 0)
	}, bytes.NewReader(iv))
	if err != nil {
		t.Fatalf("newFernetSessionCodec(): %v", err)
	}
	encoded, err := fixed.Encode(fernetTestPayload)
	if err != nil || encoded != fernetPythonToken {
		t.Fatalf("Encode() = (%q, %v), want Python-compatible token", encoded, err)
	}
}

func TestFernetSessionCodecRejectsInvalidTokens(t *testing.T) {
	codec, err := NewFernetSessionCodec(fernetTestKey)
	if err != nil {
		t.Fatalf("NewFernetSessionCodec(): %v", err)
	}
	raw, err := base64.URLEncoding.DecodeString(fernetPythonToken)
	if err != nil {
		t.Fatalf("decoding fixture: %v", err)
	}
	tamperedMAC := append([]byte(nil), raw...)
	tamperedMAC[len(tamperedMAC)-1] ^= 1
	tamperedCiphertext := append([]byte(nil), raw...)
	tamperedCiphertext[1+fernetTimestampLen+fernetIVLen] ^= 1

	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "malformed base64", value: "not a Fernet token"},
		{name: "short token", value: base64.URLEncoding.EncodeToString([]byte{fernetVersion})},
		{name: "wrong version", value: base64.URLEncoding.EncodeToString(append([]byte{0x81}, raw[1:]...))},
		{name: "modified authentication tag", value: base64.URLEncoding.EncodeToString(tamperedMAC)},
		{name: "modified ciphertext", value: base64.URLEncoding.EncodeToString(tamperedCiphertext)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := codec.Decode(test.value); !errors.Is(err, ErrFernetAuthentication) {
				t.Fatalf("Decode() error = %v, want ErrFernetAuthentication", err)
			}
		})
	}
	wrongKey, err := NewFernetSessionCodec(base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{1}, fernetKeyLen)))
	if err != nil {
		t.Fatalf("NewFernetSessionCodec(wrong key): %v", err)
	}
	if _, err := wrongKey.Decode(fernetPythonToken); !errors.Is(err, ErrFernetAuthentication) {
		t.Fatalf("Decode() with wrong key error = %v, want ErrFernetAuthentication", err)
	}
}

func TestFernetSessionCodecKeyAndPaddingValidation(t *testing.T) {
	for _, key := range []string{"not base64", base64.URLEncoding.EncodeToString(make([]byte, fernetKeyLen-1))} {
		if _, err := NewFernetSessionCodec(key); !errors.Is(err, ErrInvalidFernetKey) {
			t.Fatalf("NewFernetSessionCodec(%q) error = %v, want ErrInvalidFernetKey", key, err)
		}
	}
	for _, test := range []struct {
		name  string
		input []byte
		valid bool
	}{
		{name: "valid full block", input: append([]byte("0123456789abcdef"), bytes.Repeat([]byte{16}, 16)...), valid: true},
		{name: "zero padding", input: append([]byte("0123456789abcde"), 0), valid: false},
		{name: "inconsistent padding", input: append([]byte("0123456789abc"), 3, 3, 2), valid: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, ok := fernetPKCS7Unpad(test.input, aes.BlockSize)
			if ok != test.valid {
				t.Fatalf("fernetPKCS7Unpad() ok = %v, want %v", ok, test.valid)
			}
		})
	}
}

func TestFernetSessionStoreLoadsPythonFixtureAndEncryptsAtRest(t *testing.T) {
	codec, err := NewFernetSessionCodec(fernetTestKey)
	if err != nil {
		t.Fatalf("NewFernetSessionCodec(): %v", err)
	}
	path := filepath.Join(t.TempDir(), "session.json")
	mustWriteSessionFixture(t, path, fernetPythonSessionToken)
	store := mustSessionStore(t, SessionStoreConfig{Path: path, Codec: codec})
	state, err := store.Load()
	if err != nil || state == nil || state.PlanState.Status != "abandoned" {
		t.Fatalf("Load(Python Fernet fixture) = (%#v, %v)", state, err)
	}
	if err := store.Save([]map[string]any{{"role": "user", "content": "sensitive marker"}}, NewPlanState()); err != nil {
		t.Fatalf("Save(): %v", err)
	}
	raw, err := SafeRead(path)
	if err != nil || strings.Contains(raw, "sensitive marker") {
		t.Fatalf("encrypted session = (%q, %v), want no plaintext", raw, err)
	}
	state, err = store.Load()
	if err != nil || state == nil || state.Messages[0]["content"] != "sensitive marker" {
		t.Fatalf("Load() after encrypted save = (%#v, %v)", state, err)
	}
}

func TestFernetSessionCodecDoesNotApplyTokenTTL(t *testing.T) {
	codec, err := NewFernetSessionCodec(fernetTestKey)
	if err != nil {
		t.Fatalf("NewFernetSessionCodec(): %v", err)
	}
	// Python 的 FernetSessionCodec.decrypt 未传 ttl；过期由 SessionStore 的文件 mtime 判断。
	if _, err := codec.Decode(fernetPythonToken); err != nil {
		t.Fatalf("Decode(old token) error = %v, want no token TTL", err)
	}
}

func TestSessionStoreFromEnv(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		wantError  bool
		wantFernet bool
	}{
		{name: "plaintext"},
		{name: "invalid encryption key", key: "fernet-key", wantError: true},
		{name: "Fernet encryption", key: fernetTestKey, wantFernet: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "configured.json")
			t.Setenv("NANOCODE_SESSION_FILE", path)
			t.Setenv("NANOCODE_SESSION_MAX_AGE_DAYS", "1.5")
			t.Setenv("NANOCODE_SESSION_ENCRYPTION_KEY", test.key)
			store, err := SessionStoreFromEnv(root)
			if test.wantError {
				if !errors.Is(err, ErrInvalidFernetKey) || store != nil {
					t.Fatalf("SessionStoreFromEnv() = (%#v, %v), want encryption error", store, err)
				}
				return
			}
			wantPath, pathErr := canonicalPath(path)
			if pathErr != nil {
				t.Fatalf("canonicalPath(): %v", pathErr)
			}
			if err != nil || store.Path != wantPath || store.MaxAge != 36*time.Hour {
				t.Fatalf("SessionStoreFromEnv() = (%#v, %v), want configured store", store, err)
			}
			_, isFernet := store.codec.(*FernetSessionCodec)
			if isFernet != test.wantFernet {
				t.Fatalf("SessionStoreFromEnv() codec = %T, want Fernet=%v", store.codec, test.wantFernet)
			}
		})
	}
}

func TestSessionPayloadRevisionMatchesSHA256(t *testing.T) {
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if got := sessionPayloadRevision("hello"); got != want {
		t.Fatalf("sessionPayloadRevision() = %q, want %q", got, want)
	}
}

func TestSessionStoreSerializesConcurrentCheckpoints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	store, _ := NewSessionStore(path)
	start := make(chan struct{})
	errorsByWriter := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, content := range []string{"first", "second"} {
		go func() {
			ready.Done()
			<-start
			errorsByWriter <- store.Save([]map[string]any{{"role": "user", "content": content}}, NewPlanState())
		}()
	}
	ready.Wait()
	close(start)
	for range 2 {
		if err := <-errorsByWriter; err != nil {
			t.Fatalf("concurrent Save(): %v", err)
		}
	}
	state, err := store.Load()
	if err != nil || state == nil || len(state.Messages) != 1 {
		t.Fatalf("Load() after concurrent saves = (%#v, %v)", state, err)
	}
}
