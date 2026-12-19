package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeBaseAddsV1WhenBareHostIsNotTheAPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!DOCTYPE html><html>Sign in</html>"))
		case "/v1/models":
			if r.Header.Get("Authorization") != "Bearer secret" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"authentication required"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, changed := NormalizeBase(context.Background(), srv.URL, "secret")
	if !changed || got != srv.URL+"/v1" {
		t.Fatalf("got %q changed=%v, want %s", got, changed, srv.URL+"/v1")
	}
}

func TestNormalizeBaseKeepsBareHostWhenItServesModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("probed %s, want only /models", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer srv.Close()

	got, changed := NormalizeBase(context.Background(), srv.URL+"/", "")
	if changed || got != srv.URL {
		t.Fatalf("got %q changed=%v, want the bare base unchanged", got, changed)
	}
}

func TestNormalizeBaseTrustsAnExplicitV1(t *testing.T) {
	// A closed port. Dialing it would still return quickly, but an explicit
	// /v1 must not be probed at all — the function returns before any request.
	got, changed := NormalizeBase(context.Background(), "http://127.0.0.1:1/v1", "")
	if changed || got != "http://127.0.0.1:1/v1" {
		t.Fatalf("got %q changed=%v", got, changed)
	}
}

func TestNormalizeBaseLeavesUnreachableEndpointAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	srv.Close()

	got, changed := NormalizeBase(context.Background(), srv.URL, "")
	if changed || got != srv.URL {
		t.Fatalf("got %q changed=%v, want the configured base", got, changed)
	}
}
