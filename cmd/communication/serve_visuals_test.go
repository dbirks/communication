package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// ADR-0097 § 2's mount, proven on the handler `communication serve` actually runs.
// A route that exists in internal/api but is never registered is invisible, and the
// failure this test exists to catch is exactly that: the CLI inside an agent session
// getting a 404 "no endpoint" for a tool the profile had enabled.
//
// What can be proven without a database is the mount and the two doors' fail-closed
// shape — every one of these requests is unauthenticated in some way, and each must
// be refused by the chain in front of the route rather than by an absent route. The
// authorization semantics themselves (a token of conversation A refusing B, the
// cookie door refusing a vis_ bearer, the compare-and-swap 409) are
// internal/api/visuals_test.go's subject and the store round-trips in
// internal/store/postgres/visuals_api_test.go.

// visServeRoutes is every visuals operation openapi.yaml declares, plus the browser
// rail under the conversation path. A path the contract states and serve does not
// mount answers 404 with "no endpoint" — which is the assertion below, spelled out
// rather than folded into the general M2 route test because this surface crosses two
// credential doors and deserves its own failure message.
var visServeRoutes = [][2]string{
	{"GET", "/api/v1/conversations/" + cnvTestConv + "/visuals"},
	{"GET", "/api/v1/visuals"},
	{"POST", "/api/v1/visuals/publish"},
	{"GET", "/api/v1/visuals/" + cnvTestConv},
	{"POST", "/api/v1/visuals/" + cnvTestConv + "/revise"},
}

const cnvTestConv = "01987a70-1111-7000-8000-abcdef012345"

func TestServeStackVisualsRoutesAreMounted(t *testing.T) {
	srv := httptest.NewServer(cnvMountServeStack(t))
	defer srv.Close()

	for _, r := range visServeRoutes {
		method, path := r[0], r[1]
		for _, cred := range []struct {
			name   string
			header func(*http.Request)
			want   []int
		}{
			// An anonymous request never reaches the credential layer: the session
			// Authenticator (or RequireVisuals, for the bearer-only routes) refuses it.
			{"anonymous", func(*http.Request) {}, []int{http.StatusUnauthorized}},
			// A well-formed but unknown bearer: this stack was built on an unreachable
			// pool, so the verifier cannot answer and the honest reply is 503 — the
			// routes' own rule (a datastore failure must not be dressed up as "your
			// token is bad"). Either answer proves what this test is for: the route is
			// mounted, and no unverified credential wrote anything.
			{"unknown vis_ token", func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer vis_"+pad("unknown", 43))
			}, []int{http.StatusUnauthorized, http.StatusServiceUnavailable}},
		} {
			req, err := http.NewRequest(method, srv.URL+path, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			cred.header(req)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("%s %s (%s): %v", method, path, cred.name, err)
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				t.Errorf("%s %s (%s) = 404: the visuals route is not mounted in serve (%s)", method, path, cred.name, body)
				continue
			}
			if !slices.Contains(cred.want, resp.StatusCode) {
				t.Errorf("%s %s (%s) = %d, want %v (%s)", method, path, cred.name, resp.StatusCode, cred.want, body)
			}
			if got := resp.Header.Get("X-Communication-Replica"); got != "api-test" {
				t.Errorf("%s replica header = %q, want api-test", path, got)
			}
		}
	}
}

// TestServeStackVisualsTokenCannotReachTheBrowserRail is the door discipline that
// the ADR states as a rule and not a convention: no request is authorized by two
// credentials at once, and a visuals token cannot open the browser's conversation
// read. Without the mount this would be a 404 from ServeMux — which is why it is a
// serve test and not only a route test.
func TestServeStackVisualsTokenCannotReachTheBrowserRail(t *testing.T) {
	srv := httptest.NewServer(cnvMountServeStack(t))
	defer srv.Close()

	req, err := http.NewRequest("GET", srv.URL+"/api/v1/conversations/"+cnvTestConv+"/visuals", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer vis_"+pad("crossdoor", 43))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("browser rail with a visuals token: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("browser rail with a visuals token = %d, want 401 (%s)", resp.StatusCode, body)
	}
}

func pad(s string, n int) string {
	for len(s) < n {
		s += "0"
	}
	return s[:n]
}
