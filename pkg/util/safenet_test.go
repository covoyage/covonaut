package util

import (
	"net/http"
	"net/netip"
	"net/url"
	"testing"
)

func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"100.64.0.1", false},
		{"100.100.100.200", false},
		{"192.0.0.1", false},
		{"198.18.0.1", false},
		{"240.0.0.1", false},
		{"::", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"fe80::1", false},
		{"fc00::1", false},
		{"64:ff9b::127.0.0.1", false},
		{"2001::1", false},
		{"2002:7f00:0001::", false},
		{"fe80::1%en0", false},
	}
	for _, tc := range cases {
		addr := netip.MustParseAddr(tc.ip)
		if got := IsPublicIP(addr); got != tc.want {
			t.Errorf("IsPublicIP(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestParseIPOrLegacy(t *testing.T) {
	cases := []struct {
		host string
		want string
		ok   bool
	}{
		{"127.0.0.1", "127.0.0.1", true},
		{"127.1", "127.0.0.1", true},
		{"0x7f000001", "127.0.0.1", true},
		{"2130706433", "127.0.0.1", true},
		{"0177.0.0.1", "127.0.0.1", true},
		{"example.com", "", false},
	}
	for _, tc := range cases {
		addr, ok := ParseIPOrLegacy(tc.host)
		if ok != tc.ok || (ok && addr.String() != tc.want) {
			t.Errorf("ParseIPOrLegacy(%q) = (%v, %v), want (%s, %v)", tc.host, addr, ok, tc.want, tc.ok)
		}
	}
}

func TestCheckURLAndStripHeaders(t *testing.T) {
	p := Policy{AllowHTTP: true, ErrorPrefix: "test"}
	for _, raw := range []string{
		"http://127.0.0.1/",
		"http://127.1/",
		"http://0x7f000001/",
		"http://100.100.100.200/latest/meta-data/",
		"http://localhost:8080/",
		"ftp://example.com/",
		"https://user:pass@example.com/",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %s: %v", raw, err)
		}
		if err := p.CheckURL(u); err == nil {
			t.Errorf("expected %s to be blocked", raw)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, "https://b.example/path", nil)
	prev, _ := http.NewRequest(http.MethodGet, "https://a.example/path", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-API-Key", "k")
	if err := StripAuthOnCrossHostRedirect(req, []*http.Request{prev}); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "" || req.Header.Get("X-API-Key") != "" {
		t.Fatalf("expected auth headers stripped, got %v", req.Header)
	}
}
