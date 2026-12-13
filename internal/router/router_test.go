package router

import (
	"testing"

	"github.com/tonywonguf/ferry/internal/config"
)

func TestMatch(t *testing.T) {
	r := New([]config.Route{
		{Name: "root", PathPrefix: "/"},
		{Name: "api", PathPrefix: "/api/"},
		{Name: "api-v2", PathPrefix: "/api/v2/"},
		{Name: "a-host", Host: "a.example.com", PathPrefix: "/api/"},
		{Name: "tie-first", Host: "t.example.com", PathPrefix: "/x"},
		{Name: "tie-second", Host: "t.example.com", PathPrefix: "/x"},
		{Name: "tie-any", PathPrefix: "/x"},
		{Name: "only-b", Host: "b.example.com", PathPrefix: "/b"},
	})
	tests := []struct {
		host, path, want string
	}{
		{"other.com", "/", "root"},
		{"other.com", "/nothing", "root"},
		{"other.com", "/api/users", "api"},
		{"other.com", "/api/v2/users", "api-v2"},
		{"other.com", "/api", "root"},
		{"a.example.com", "/api/users", "a-host"},
		{"A.Example.COM:8080", "/api/users", "a-host"},
		{"a.example.com.", "/api/users", "a-host"},
		{"a.example.com", "/api/v2/users", "api-v2"},
		{"t.example.com", "/x/1", "tie-first"},
		{"z.example.com", "/x/1", "tie-any"},
		{"b.example.com", "/b", "only-b"},
		{"c.example.com", "/b", "root"},
	}
	for _, tc := range tests {
		got := r.Match(tc.host, tc.path)
		if got == nil || got.Name != tc.want {
			t.Errorf("Match(%q,%q) = %v, want %s", tc.host, tc.path, got, tc.want)
		}
	}
}

func TestMatchNone(t *testing.T) {
	r := New([]config.Route{{Name: "a", Host: "a.com", PathPrefix: "/"}})
	if got := r.Match("b.com", "/"); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
	if got := New(nil).Match("a.com", "/"); got != nil {
		t.Fatalf("empty router returned %v", got)
	}
}

func TestPrefixSegmentBoundary(t *testing.T) {
	tests := []struct {
		path, prefix string
		want         bool
	}{
		{"/api", "/api", true},
		{"/api/", "/api", true},
		{"/api/x", "/api", true},
		{"/apix", "/api", false},
		{"/ap", "/api", false},
		{"/api-v2/x", "/api", false},
		{"/api/x", "/api/", true},
		{"/api/", "/api/", true},
		{"/api", "/api/", false},
		{"/", "/", true},
		{"/anything", "/", true},
		{"/a/b/c", "/a/b", true},
		{"/a/bc", "/a/b", false},
	}
	for _, tc := range tests {
		if got := PrefixMatch(tc.path, tc.prefix); got != tc.want {
			t.Errorf("PrefixMatch(%q, %q) = %v, want %v", tc.path, tc.prefix, got, tc.want)
		}
	}
}

func TestMatchSegmentBoundary(t *testing.T) {
	r := New([]config.Route{
		{Name: "api", PathPrefix: "/api"},
		{Name: "apix", PathPrefix: "/apix"},
		{Name: "api-slash", PathPrefix: "/api/v1/"},
	})
	tests := []struct{ path, want string }{
		{"/api", "api"},
		{"/api/users", "api"},
		{"/apix", "apix"},
		{"/apix/y", "apix"},
		{"/api/v1/x", "api-slash"},
		{"/api/v1", "api"},
	}
	for _, tc := range tests {
		got := r.Match("h", tc.path)
		if got == nil || got.Name != tc.want {
			t.Errorf("Match(%q) = %v, want %s", tc.path, got, tc.want)
		}
	}
	if got := r.Match("h", "/apiz"); got != nil {
		t.Errorf("Match(/apiz) = %s, want nil (no segment boundary)", got.Name)
	}
}
