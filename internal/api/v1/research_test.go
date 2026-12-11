package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Haul shares the VPN's network, where the other apps' names cannot be
// looked up. The failure has to be told apart from an app that is down:
// only the first is worth trying again by address.
func TestCallSiblingResearch_NameLookupFailureIsRecognised(t *testing.T) {
	_, err := callSiblingResearch(context.Background(), "http://no-such-host.invalid:8282", "key", "abc")
	if err == nil || !isNameLookupFailure(err) {
		t.Fatalf("err = %v; want a name lookup failure", err)
	}

	// A host that resolves but refuses the connection is not one.
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()
	_, err = callSiblingResearch(context.Background(), addr, "key", "abc")
	if err == nil || isNameLookupFailure(err) {
		t.Fatalf("err = %v; want a connection failure, not a name lookup failure", err)
	}
}

func TestCallSiblingResearch_ByAddress(t *testing.T) {
	var gotPath, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey = r.URL.Path, r.Header.Get("X-Api-Key")
		_, _ = w.Write([]byte(`{"result":"grabbed","release_title":"Another.Release"}`))
	}))
	defer srv.Close()
	if !strings.HasPrefix(srv.URL, "http://127.0.0.1:") {
		t.Skipf("test server is at %s, not an address", srv.URL)
	}

	out, err := callSiblingResearch(context.Background(), srv.URL, "the-key", "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != "grabbed" || out.ReleaseTitle != "Another.Release" {
		t.Errorf("out = %+v", out)
	}
	if gotPath != "/api/v1/grabs/by-hash/abc123/research" || gotKey != "the-key" {
		t.Errorf("called %s with key %q", gotPath, gotKey)
	}
}
