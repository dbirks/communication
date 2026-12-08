package worker

import (
	"strings"
	"testing"
)

func TestMaskTokenRuns(t *testing.T) {
	in := "error: auth sk-ant-oat01-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789 failed at /usr/local/lib/node_modules/x.js"
	got := maskTokenRuns(in)
	if strings.Contains(got, "AbCdEfGh") {
		t.Fatalf("token survived: %q", got)
	}
	if !strings.Contains(got, "/usr/local/lib/node_modules/x.js") {
		t.Fatalf("path was masked: %q", got)
	}
}
