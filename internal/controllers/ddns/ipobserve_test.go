package ddns

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestCheckPublic(t *testing.T) {
	rejected := []string{
		"0.0.0.0", "0.1.2.3", "10.1.2.3", "100.64.0.1", "100.127.255.254", "127.0.0.1",
		"169.254.1.1", "172.16.0.1", "172.31.255.255", "192.0.0.8", "192.0.2.1",
		"192.88.99.1", "192.168.1.1", "198.18.0.1", "198.19.255.255", "198.51.100.7",
		"203.0.113.9", "224.0.0.1", "239.255.255.250", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:8.8.8.8", "64:ff9b::808:808", "64:ff9b:1::1", "100::1",
		"2001::1", "2001:2::1", "2001:10::1", "2001:20::1", "2001:db8::1", "2002:c000:204::1",
		"3fff::1", "fc00::1", "fd12:3456::1", "fe80::1", "fec0::1", "ff02::1", "::8.8.8.8",
		"4000::1",
	}
	for _, s := range rejected {
		if err := checkPublic(netip.MustParseAddr(s)); !errors.Is(err, errNonPublic) {
			t.Errorf("%s: want rejected, got %v", s, err)
		}
	}
	accepted := []string{
		"1.1.1.1", "8.8.8.8", "100.63.255.255", "100.128.0.1", "172.32.0.1", "192.0.1.1",
		"198.20.0.1", "203.0.114.1", "223.255.255.254",
		"2606:4700:4700::1111", "2001:4860:4860::8888", "2a00:1450:4001::1", "2001:4:112::1",
	}
	for _, s := range accepted {
		if err := checkPublic(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s: want accepted, got %v", s, err)
		}
	}
	if err := checkPublic(netip.Addr{}); err == nil {
		t.Error("zero addr accepted")
	}
}

func TestParseFamilyAddr(t *testing.T) {
	cases := []struct {
		in   string
		f    family
		want string
	}{
		{"8.8.8.8", v4, "8.8.8.8"},
		{"::ffff:8.8.8.8", v4, "8.8.8.8"},
		{"2001:4860::1", v6, "2001:4860::1"},
		{"2001:4860::1", v4, ""},
		{"8.8.8.8", v6, ""},
		{"::ffff:8.8.8.8", v6, ""},
		{"fe80::1%eth0", v6, ""},
		{"<html>nope</html>", v4, ""},
		{"", v4, ""},
	}
	for _, tc := range cases {
		a, err := parseFamilyAddr(tc.in, tc.f)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%q/%s: want error, got %s", tc.in, tc.f, a)
			}
			continue
		}
		if err != nil || a.String() != tc.want {
			t.Errorf("%q/%s: got %s %v", tc.in, tc.f, a, err)
		}
	}
}

// ipServer serves a fixed body (status 200 unless body starts with "!").
func ipServer(t *testing.T, body string) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(body, "!") {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func testObserver(trace string) *ipObserver {
	return &ipObserver{
		clientFor:  func(family) *http.Client { return http.DefaultClient },
		traceURLs:  map[family]string{v4: trace, v6: trace},
		ifaceAddrs: func(string) ([]netip.Addr, error) { return nil, errors.New("no iface") },
	}
}

func TestObserveQuorum(t *testing.T) {
	trace := ipServer(t, "fl=1\nh=1.1.1.1\nip=203.0.114.5\nts=1\nvisit_scheme=https\nuag=hearthctl\ncolo=EZE\n")
	good := func() string { return ipServer(t, "203.0.114.5\n") }
	other := ipServer(t, "203.0.114.6")
	html := ipServer(t, "<html><body>rate limited</body></html>")
	v6addr := ipServer(t, "2001:4860::1")
	down := ipServer(t, "!")
	cgnat := ipServer(t, "100.64.1.2")
	big := ipServer(t, strings.Repeat("1", 300))

	cases := []struct {
		name    string
		srcs    []string
		quorum  int
		want    string
		wantErr error
	}{
		{"all agree", []string{good(), good(), SourceCloudflareTrace}, 2, "203.0.114.5", nil},
		{"one dissents", []string{good(), other, SourceCloudflareTrace}, 2, "203.0.114.5", nil},
		{"partial failure still quorum", []string{good(), down, SourceCloudflareTrace}, 2, "203.0.114.5", nil},
		{"disagree", []string{good(), other}, 2, "", errNoQuorum},
		{"tie with quorum 1", []string{good(), other}, 1, "", errNoQuorum},
		{"garbage html", []string{good(), html, big}, 2, "", errNoQuorum},
		{"wrong family", []string{good(), v6addr, v6addr}, 2, "", errNoQuorum},
		{"all down", []string{down, down + "/x"}, 1, "", errNoQuorum},
		{"cgnat agreed", []string{cgnat, cgnat + "/2"}, 2, "100.64.1.2", errNonPublic},
	}
	o := testObserver(trace)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obs := o.observe(context.Background(), v4, tc.srcs, tc.quorum)
			if tc.wantErr != nil {
				if !errors.Is(obs.Err, tc.wantErr) {
					t.Fatalf("want %v, got %v (addr %s)", tc.wantErr, obs.Err, obs.Addr)
				}
			} else if obs.Err != nil {
				t.Fatalf("unexpected error: %v failed=%v", obs.Err, obs.Failed)
			}
			if tc.want != "" && obs.Addr.String() != tc.want {
				t.Fatalf("addr %s want %s", obs.Addr, tc.want)
			}
		})
	}
}

func TestObserveInterface(t *testing.T) {
	o := testObserver("")
	o.ifaceAddrs = func(string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.168.1.2"), netip.MustParseAddr("fe80::1"),
			netip.MustParseAddr("fd00::2"), netip.MustParseAddr("2a00:1450:4001::7")}, nil
	}
	if obs := o.observeInterface("eth0"); obs.Err != nil || obs.Addr.String() != "2a00:1450:4001::7" {
		t.Fatalf("got %+v", obs)
	}
	o.ifaceAddrs = func(string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("fe80::1")}, nil }
	if obs := o.observeInterface("eth0"); !errors.Is(obs.Err, errNoQuorum) {
		t.Fatalf("got %+v", obs)
	}
}
