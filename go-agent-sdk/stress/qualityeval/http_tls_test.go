package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// This is a local TLS protocol test, not model-quality evidence.
func TestHTTP1ALPNIsExplicitWithoutDisablingCertificateVerification(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.ProtoMajor != 1 || r.TLS == nil || (r.TLS.NegotiatedProtocol != "" && r.TLS.NegotiatedProtocol != "http/1.1") {
			t.Errorf("unexpected negotiated protocol: %s", r.Proto)
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"local TLS fixture"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	t.Setenv("OPENAI_API_KEY", "local-test-only")
	t.Setenv("OPENAI_API_BASE", server.URL)
	p, err := newProvider(testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer p.client.CloseIdleConnections()
	transport := p.client.Transport.(*http.Transport)
	if transport.TLSClientConfig.InsecureSkipVerify || !reflect.DeepEqual(transport.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatal("TLS verification weakened or HTTP/2 still advertised")
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport.TLSClientConfig.RootCAs = roots
	out, err := p.Generate(context.Background(), agent.ModelRequest{Model: "local-not-llm", MaxOutputTokens: 900}, nil)
	if err != nil || !out.Complete || calls.Load() != 1 {
		t.Fatalf("TLS single-attempt failed: calls=%d err=%v", calls.Load(), err)
	}
}
