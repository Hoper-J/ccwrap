package modelalias

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestThinkingSignaturesOptIn(t *testing.T) {
	const messages = `[{"role":"user","content":[{"type":"thinking","signature":"user"}]},` +
		`{"role":"assistant","custom":true,"content":[{"type":"thinking","thinking":"","signature":"first"},` +
		`{"type":"redacted_thinking","data":"opaque","signature":"unrelated"},` +
		`{"type":"tool_use","id":"call","name":"Read","input":{"signature":"nested","size":9007199254740993}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"result"}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"second","extra":42},{"type":"text","text":"done"}]},` +
		`{"role":"assistant","content":"not an array"}]`
	const body = `{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"omitted"},"messages":` + messages + `}`
	for _, tc := range []struct {
		name, flag, model, path string
		strip                   bool
	}{
		{"default", "", "gpt-6", "/v1/messages", false},
		{"disabled", "0", "gpt-6", "/v1/messages", false},
		{"Claude target", "1", "claude-sonnet-5-5", "/v1/messages", false},
		{"unmapped", "1", "*", "/v1/messages", false},
		{"non Claude", "1", "gpt-6", "/v1/messages", true},
		{"count tokens", "true", "gpt-6", "/v1/messages/count_tokens", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CCWRAP_STRIP_THINKING_SIGNATURES", tc.flag)
			t.Setenv(envKeepClaudeMetadata, "1") // independent switches
			out, _, err := RewriteJSONRequestBody(tc.path, []byte(body), mustNew(t, map[string]string{"*": tc.model}))
			if err != nil {
				t.Fatal(err)
			}
			if !tc.strip && !bytes.Contains(out, []byte(messages)) {
				t.Fatalf("history changed: %s", out)
			}
			want := body
			if tc.strip {
				want = strings.NewReplacer(`,"signature":"first"`, "", `,"signature":"second"`, "").Replace(want)
			}
			if tc.model != "*" {
				want = strings.Replace(want, "claude-opus-5-5", tc.model, 1)
			}
			if !bytes.Equal(canonicalJSON(t, []byte(want)), canonicalJSON(t, out)) {
				t.Fatalf("wrong history or lost fields: %s", out)
			}
		})
	}
}

func canonicalJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
