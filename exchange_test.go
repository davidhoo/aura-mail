package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExchangeServiceTestConnection(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer token-123" {
			t.Fatalf("missing bearer token")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"displayName":"Aura Test","mail":"test@example.com"}`))
	}))
	defer server.Close()

	client := server.Client()
	service := &ExchangeService{client: client}
	result, err := service.TestConnection(context.Background(), ExchangeConnectionConfig{
		Endpoint:    server.URL,
		AccessToken: "token-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Mailbox != "test@example.com" {
		t.Fatalf("unexpected mailbox %q", result.Mailbox)
	}
}

func TestGraphProfileURLRequiresHTTPS(t *testing.T) {
	if _, err := graphProfileURL("http://graph.example.com", ""); err == nil {
		t.Fatal("expected HTTPS validation error")
	}
	url, err := graphProfileURL("https://graph.example.com/v1.0/", "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://graph.example.com/v1.0/users/user@example.com" {
		t.Fatalf("unexpected URL %q", url)
	}
}

func TestDefaultExchangeHTTPClientUsesModernTLS(t *testing.T) {
	client := defaultExchangeHTTPClient()
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("expected TLS 1.2 minimum")
	}
}
