package registry

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestVerifyBodyBoundAgentSnapshot(t *testing.T) {
	store := NewMemoryStore()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Register(&Agent{ID: "agent", Namespace: "realm-a", PublicKey: HexKey(pub)}); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(store)
	body := []byte(`{"title":"hello"}`)
	makeRequest := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/kanban/v1/cards", bytes.NewReader(body))
		ts := fmt.Sprint(time.Now().Unix())
		digest := sha256Hex(body)
		r.Header.Set(HeaderAgentID, "agent")
		r.Header.Set(HeaderAgentTS, ts)
		r.Header.Set(HeaderAgentBodySHA256, digest)
		r.Header.Set(HeaderAgentSig, hex.EncodeToString(ed25519.Sign(priv, agentSigPayload(r.Method, r.URL.Path, ts, digest))))
		return r
	}
	r := makeRequest()
	identity, err := h.VerifyBodyBoundAgent(httptest.NewRecorder(), r)
	if err != nil {
		t.Fatal(err)
	}
	if identity.ID != "agent" || identity.Namespace != "realm-a" || !bytes.Equal(identity.PublicKey, pub) {
		t.Fatalf("wrong snapshot: %+v", identity)
	}
	restored, err := io.ReadAll(r.Body)
	if err != nil || !bytes.Equal(restored, body) {
		t.Fatalf("body not restored: %q %v", restored, err)
	}
	identity.PublicKey[0] ^= 1
	again, err := h.VerifyBodyBoundAgent(httptest.NewRecorder(), makeRequest())
	if err != nil || !bytes.Equal(again.PublicKey, pub) {
		t.Fatal("snapshot key was not copied")
	}
	for name, change := range map[string]func(*http.Request){
		"unbound":          func(r *http.Request) { r.Header.Del(HeaderAgentBodySHA256) },
		"tampered":         func(r *http.Request) { r.Body = io.NopCloser(bytes.NewReader([]byte("changed"))) },
		"spoofed":          func(r *http.Request) { r.Header.Set(HeaderAgentID, "other") },
		"duplicate digest": func(r *http.Request) { r.Header.Add(HeaderAgentBodySHA256, r.Header.Get(HeaderAgentBodySHA256)) },
	} {
		t.Run(name, func(t *testing.T) {
			r := makeRequest()
			change(r)
			got, err := h.VerifyBodyBoundAgent(httptest.NewRecorder(), r)
			if err == nil || got.ID != "" || got.Namespace != "" || len(got.PublicKey) != 0 {
				t.Fatalf("refusal leaked identity: %+v %v", got, err)
			}
		})
	}
}
