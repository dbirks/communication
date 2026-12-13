package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The local profile binds 127.0.0.1 and holds a session that is an org admin
// (ADR-0096 L-D4 §3). restrictLoopback is what keeps a browser tricked into
// resolving a hostile name to loopback — DNS rebinding — from driving that
// session, so the guard has to cover the whole server, not the login route only.
// These tests pin both halves of the rule: the Host header's name and port, and
// the peer address it arrived from.

const testLoopbackPort = 34567

func TestRestrictLoopbackTable(t *testing.T) {
	cases := []struct {
		name       string
		host       string
		remoteAddr string
		forwarded  string // X-Forwarded-Host
		want       int
	}{
		{name: "the bound loopback host", host: "127.0.0.1:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{name: "localhost is the same origin to a browser", host: "localhost:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{name: "IPv6 loopback", host: "[::1]:34567",
			remoteAddr: "[::1]:55555", want: http.StatusOK},
		{name: "host case is not identity", host: "LOCALHOST:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{name: "rebound hostname", host: "evil.example:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{name: "another loopback address is another name", host: "127.0.0.53:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{name: "nip.io resolves to loopback and is still not a loopback name",
			host: "127.0.0.1.nip.io:34567", remoteAddr: "127.0.0.1:55555",
			want: http.StatusMisdirectedRequest},
		{name: "suffix trick on a loopback name", host: "evil127.0.0.1:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{name: "prefix trick on localhost", host: "localhost.evil.example:34567",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{name: "wrong port on the right host", host: "127.0.0.1:34568",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		// A port-less Host names the scheme default, 80; on any other bound port
		// that read still refuses, which is the same answer as before.
		{name: "port-less Host on a server bound to 34567 is port 80, not us",
			host: "localhost", remoteAddr: "127.0.0.1:55555",
			want: http.StatusMisdirectedRequest},
		{name: "unparsable port", host: "localhost:http",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{name: "empty Host", host: "",
			remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{name: "loopback Host from a routable peer", host: "127.0.0.1:34567",
			remoteAddr: "10.0.0.5:55555", want: http.StatusMisdirectedRequest},
		{name: "loopback Host over IPv6 from a routable peer", host: "localhost:34567",
			remoteAddr: "2001:db8::1:55555", want: http.StatusMisdirectedRequest},
		{name: "a peer address that is not an address", host: "localhost:34567",
			remoteAddr: "", want: http.StatusMisdirectedRequest},
		{name: "X-Forwarded-Host names loopback and changes nothing",
			host: "evil.example:34567", remoteAddr: "127.0.0.1:55555",
			forwarded: "localhost:34567", want: http.StatusMisdirectedRequest},
		{name: "X-Forwarded-Host is not consulted on an accepted request",
			host: "localhost:34567", remoteAddr: "127.0.0.1:55555",
			forwarded: "evil.example:34567", want: http.StatusOK},
	}

	h := restrictLoopback(testLoopbackPort, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The Host is set separately from the target: a hostile or malformed
			// Host header is what the guard reads, and it need not be the URL.
			req := httptest.NewRequest(http.MethodGet, "http://target.invalid/api/v1/system/health", nil)
			req.Host = c.host
			req.RemoteAddr = c.remoteAddr
			if c.forwarded != "" {
				req.Header.Set("X-Forwarded-Host", c.forwarded)
			}
			rec := do(t, h, req)
			if rec.Code != c.want {
				t.Fatalf("Host %q from %q: status = %d, want %d",
					c.host, c.remoteAddr, rec.Code, c.want)
			}
			if c.want == http.StatusMisdirectedRequest {
				if rec.Body.Len() != 0 {
					t.Errorf("a 421 carried a body: %q", rec.Body.String())
				}
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("Cache-Control = %q, want no-store", got)
				}
				// Nothing of the rejected Host is echoed back.
				if c.host != "" && strings.Contains(rec.Body.String(), c.host) {
					t.Error("the refused Host was echoed")
				}
			}
		})
	}
}

// TestRestrictLoopbackPort80 is the `communication local --port 80` deployment:
// browsers send `Host: localhost` with no port there, so a port-less Host has to be
// read as port 80 or every route of that server 421s and the app is bricked. The
// fail-closed rule still holds for anything the parser cannot read.
func TestRestrictLoopbackPort80(t *testing.T) {
	h := restrictLoopback(80, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, c := range []struct {
		host       string
		remoteAddr string
		want       int
	}{
		{host: "localhost", remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{host: "127.0.0.1", remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{host: "[::1]", remoteAddr: "[::1]:55555", want: http.StatusOK},
		{host: "LOCALHOST", remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{host: "localhost:80", remoteAddr: "127.0.0.1:55555", want: http.StatusOK},
		{host: "localhost:8080", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{host: "localhost:443", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{host: "evil.example", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{host: "localhost", remoteAddr: "10.0.0.5:55555", want: http.StatusMisdirectedRequest},
		{host: "localhost:0", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{host: "localhost:+80", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		// A bracket-less IPv6 literal is ambiguous with a port and is not RFC 9110 form.
		{host: "::1", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
		{host: "", remoteAddr: "127.0.0.1:55555", want: http.StatusMisdirectedRequest},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://target.invalid/", nil)
		req.Host = c.host
		req.RemoteAddr = c.remoteAddr
		rec := do(t, h, req)
		if rec.Code != c.want {
			t.Errorf("Host %q from %q: status = %d, want %d", c.host, c.remoteAddr, rec.Code, c.want)
		}
	}
}

// TestRequestOverLoopbackIsThePortIndependentHalf pins the helper the local
// profile's own handlers use: same peer and name rules as the middleware, no port
// match, because a Service cannot know the port its Server bound.
func TestRequestOverLoopbackIsThePortIndependentHalf(t *testing.T) {
	for _, c := range []struct {
		name       string
		host       string
		remoteAddr string
		want       bool
	}{
		{name: "any port on a loopback name over loopback", host: "localhost:34567",
			remoteAddr: "127.0.0.1:55555", want: true},
		{name: "port 80 spelled the way a browser spells it", host: "127.0.0.1",
			remoteAddr: "127.0.0.1:55555", want: true},
		{name: "IPv6 loopback", host: "[::1]:9", remoteAddr: "::1", want: true},
		{name: "hostile name, loopback peer", host: "evil.example:34567",
			remoteAddr: "127.0.0.1:55555", want: false},
		{name: "loopback name, routable peer", host: "localhost:34567",
			remoteAddr: "10.0.0.5:55555", want: false},
		{name: "another loopback address is another name", host: "127.0.0.53:34567",
			remoteAddr: "127.0.0.1:55555", want: false},
		{name: "no Host at all", host: "", remoteAddr: "127.0.0.1:55555", want: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://target.invalid/", nil)
			req.Host = c.host
			req.RemoteAddr = c.remoteAddr
			if got := RequestOverLoopback(req); got != c.want {
				t.Errorf("RequestOverLoopback(Host %q, peer %q) = %v, want %v",
					c.host, c.remoteAddr, got, c.want)
			}
		})
	}
}

// TestLoopbackPortGuardsTheWholeServer proves the placement: the guard runs
// outside the access log, the security headers and the mux, so a refused request
// reaches no handler and no route type is an exception — not the SPA shell, not
// health, not a public auth route.
func TestLoopbackPortGuardsTheWholeServer(t *testing.T) {
	srv := New(Config{ReplicaName: "local", Version: "test", LoopbackPort: testLoopbackPort,
		PublicURL: "http://127.0.0.1:34567", Logger: discardLogger()}, nil, nil, nil)
	srv.Handle("GET /auth/local", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a handler ran for a request outside the loopback guard")
	}))

	roundTrip := func(t *testing.T, target, host, remoteAddr string, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = host
		req.RemoteAddr = remoteAddr
		for k, v := range header {
			req.Header.Set(k, v)
		}
		return do(t, srv, req)
	}

	for _, target := range []string{
		"http://127.0.0.1:34567/api/v1/system/health",
		"http://127.0.0.1:34567/",
		"http://127.0.0.1:34567/auth/local?secret=x",
		"http://127.0.0.1:34567/api/v1/me",
	} {
		rec := roundTrip(t, target, "evil.example:34567", "127.0.0.1:55555", nil)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("%s with a hostile Host: status = %d, want 421", target, rec.Code)
		}
		// The guard is outside the id/replica/logging layers, so a probe costs the
		// server nothing it can be argued about.
		if rec.Header().Get(HeaderRequestID) != "" {
			t.Errorf("%s: a refused request still carried %s", target, HeaderRequestID)
		}
		if rec.Header().Get(HeaderReplica) != "" {
			t.Errorf("%s: a refused request still carried %s", target, HeaderReplica)
		}
		if rec.Header().Get("Content-Security-Policy") != "" {
			t.Errorf("%s: a refused request still got the app security headers", target)
		}
	}

	rec := roundTrip(t, "http://127.0.0.1:34567/api/v1/system/health", "127.0.0.1:34567",
		"127.0.0.1:55555", map[string]string{"X-Forwarded-Host": "evil.example"})
	if rec.Code != http.StatusOK {
		t.Fatalf("the bound loopback Host: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("an accepted request skipped the security headers")
	}
}

// TestLoopbackPortOffIsTeamMode pins the other half of the decision: the guard is
// opt-in by port, because a team replica is addressed by its public name behind a
// proxy and refusing everything but 127.0.0.1 would take the product down.
func TestLoopbackPortOffIsTeamMode(t *testing.T) {
	for _, port := range []int{0, -1} {
		srv := New(Config{ReplicaName: "team", Version: "test", LoopbackPort: port,
			PublicURL: "https://app.example", Logger: discardLogger()}, nil, nil, nil)
		rec := do(t, srv, request(http.MethodGet, "https://app.example/api/v1/system/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("LoopbackPort %d: status = %d, want the unchanged 200", port, rec.Code)
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("LoopbackPort %d: the middleware chain changed shape", port)
		}
	}
}

func TestRemoteAddrIsLoopback(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"127.0.0.1:55555", true},
		{"127.0.0.1", true},
		{"[::1]:55555", true},
		{"::1", true},
		{"::1%lo:55555", true},
		{"10.0.0.1:55555", false},
		{"192.0.2.1:1234", false},
		{"::ffff:127.0.0.1:55555", false}, // malformed: SplitHostPort takes the last colon
		{"[2001:db8::1]:55555", false},
		{"", false},
		{"not-an-address:55555", false},
	} {
		if got := remoteAddrIsLoopback(tc.in); got != tc.want {
			t.Errorf("remoteAddrIsLoopback(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
