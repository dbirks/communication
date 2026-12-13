package visuals

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// FuzzParse checks the two properties the validator promises: it never panics,
// whatever bytes arrive, and anything it accepts survives a marshal/re-parse
// round trip unchanged. The first clause is the one that matters for a
// document an agent writes and a server stores; the second keeps the struct
// tags and the hand-written walk honest about the same document.
func FuzzParse(f *testing.F) {
	seeds := []string{
		string(readTestdata(f, "graph-flow.json")),
		string(readTestdata(f, "tree-added.json")),
		`{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing"}]}}`,
		`{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[{"path":"a/b.go","type":"file","state":"added"}]}}`,
		`{"schema":"visual-doc/v1","lens":"tree","title":"T"}`,
		`{"schema":"visual-doc/v2","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[]}}`,
		`{"schema":"visual-doc/v1","lens":"graph","title":"a\tb","graph":{"kind":"nope","direction":"RL","groups":[{"id":"A","label":"g"}],"nodes":[{"id":"a","label":"","state":"maybe","refs":[{"path":"../x","line":0}]}],"edges":[{"id":"e","from":"a","to":"b","state":"x"}]}}`,
		`{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing"}],"edges":[{"id":"e","from":"a","to":"a","state":"existing"}],"colour":"red"}}`,
		// Empty optional arrays: they must normalise to nil, or omitempty makes
		// the round trip below fail.
		`{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing"}],"groups":[]}}`,
		`{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[{"id":"a","label":"A","state":"existing","refs":[]}],"edges":[]}}`,
		`{"schema":"visual-doc/v1","lens":"graph","title":"T","graph":{"kind":"flow","nodes":[]}}`,
		`{"schema":"visual-doc/v1","lens":"tree","title":"T","tree":{"root":"r","entries":[]}}`,
		// Duplicate keys and a lone surrogate escape: both must be rejected, not
		// silently normalised.
		`{"schema":"visual-doc/v1","lens":"graph","title":"A","title":"B","graph":{"kind":"flow","nodes":[]}}`,
		`{"schema":"visual-doc/v1","lens":"graph","title":"a\ud800b","graph":{"kind":"flow","nodes":[]}}`,
		`{"lens":"graph"}`,
		`[]`,
		`null`,
		``,
		`{"`, // truncated on purpose
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, in string) {
		doc, problems := Parse([]byte(in))

		if doc == nil {
			if len(problems) == 0 {
				t.Fatalf("nil document reported no problems for %q", in)
			}
			if len(problems) > maxProblems {
				t.Fatalf("%d problems, the cap is %d", len(problems), maxProblems)
			}
			for i := 1; i < len(problems); i++ {
				if problems[i-1].Path > problems[i].Path {
					t.Fatalf("problems not sorted by path: %q before %q",
						problems[i-1].Path, problems[i].Path)
				}
			}
			for _, p := range problems {
				if p.Message == "" {
					t.Fatalf("problem without a message at %q", p.Path)
				}
				if p.Path != "" && !strings.HasPrefix(p.Path, "/") {
					t.Fatalf("problem path is not a JSON pointer: %q", p.Path)
				}
			}
			return
		}

		if len(problems) != 0 {
			t.Fatalf("accepted a document and reported %d problems: %+v", len(problems), problems)
		}
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal the accepted document: %v", err)
		}
		again, problems := Parse(out)
		if again == nil {
			t.Fatalf("a document Parse accepted re-parses as invalid: %+v\n%s", problems, out)
		}
		if len(problems) != 0 {
			t.Fatalf("round trip reported problems: %+v\n%s", problems, out)
		}
		if !reflect.DeepEqual(doc, again) {
			t.Fatalf("round trip changed the document:\n%+v\n%+v", doc, again)
		}
	})
}
