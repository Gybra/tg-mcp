package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestClientNoProxyOrRedirect(t *testing.T) {
	var stolen atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			stolen.Add(1)
		}
	}))
	defer elsewhere.Close()
	var host string
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		http.Redirect(w, r, elsewhere.URL+"/api/read/list_chats", http.StatusTemporaryRedirect)
	}))
	defer bridge.Close()
	t.Setenv("HTTP_PROXY", elsewhere.URL)
	t.Setenv("http_proxy", elsewhere.URL)
	client := NewBridgeClient(testAddress, bytes.Repeat([]byte{1}, 32))
	client.baseURL = bridge.URL
	var out any
	if err := client.Read(context.Background(), "list_chats", map[string]any{}, &out); err == nil {
		t.Fatal("redirect followed")
	}
	if stolen.Load() != 0 {
		t.Fatal("the bearer token left the bridge connection")
	}
	if host != testAddress {
		t.Fatalf("Host header %q", host)
	}
}

func TestClientNoWriteRetry(t *testing.T) {
	var requests atomic.Int32
	listener, _ := net.Listen("tcp4", "127.0.0.1:0")
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			requests.Add(1)
			buf := make([]byte, 4096)
			conn.Read(buf)
			conn.Close() // the response is lost
		}
	}()
	defer listener.Close()
	client := NewBridgeClient(testAddress, bytes.Repeat([]byte{1}, 32))
	client.baseURL = "http://" + listener.Addr().String()
	if _, err := client.Send(context.Background(), SendInput{Kind: "text", Recipient: "user:1000002", Message: "hi"}, &ApprovalProof{DraftID: "x", SignatureB64: "y"}); !errors.Is(err, ErrSendUncertain) {
		t.Fatalf("lost response must be reported as uncertain, got %v", err)
	}
	listener.Close()
	if _, err := client.Send(context.Background(), SendInput{Kind: "text", Recipient: "user:1000002", Message: "hi"}, &ApprovalProof{DraftID: "x", SignatureB64: "y"}); !errors.Is(err, ErrBridgeUnreachable) {
		t.Fatalf("a bridge that is not running must be reported as unreachable, got %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("send attempted %d times", requests.Load())
	}
}

func TestClientResponseLimit(t *testing.T) {
	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"contacts":"`))
		w.Write(bytes.Repeat([]byte("x"), maxResponseBytes))
		w.Write([]byte(`"}`))
	}))
	defer huge.Close()
	client := NewBridgeClient(testAddress, bytes.Repeat([]byte{1}, 32))
	client.baseURL = huge.URL
	var out any
	if err := client.Read(context.Background(), "search_contacts", map[string]any{"query": "a"}, &out); err == nil {
		t.Fatal("oversized bridge response accepted")
	}
}

func TestClientMapsRateLimit(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"rate_limited"}`))
	}))
	defer limited.Close()
	client := NewBridgeClient(testAddress, bytes.Repeat([]byte{1}, 32))
	client.baseURL = limited.URL
	var out any
	if err := client.Read(context.Background(), "list_chats", map[string]any{}, &out); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("got %v, want ErrRateLimited", err)
	}
}

func TestClientKeepsUserMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"not_found","message":"This phone number is not visible to you."}`))
	}))
	defer server.Close()
	client := NewBridgeClient(testAddress, bytes.Repeat([]byte{1}, 32))
	client.baseURL = server.URL
	var out any
	err := client.Read(context.Background(), "get_direct_chat_by_contact", map[string]any{}, &out)
	if !errors.Is(err, ErrNotFound) || userMessage(err) != "This phone number is not visible to you." {
		t.Fatalf("got %v (%q)", err, userMessage(err))
	}
}
