package modelalias

import (
	"bytes"
	"encoding/json"
)

// Some Messages gateways interpret a thinking signature as their backend's
// encrypted reasoning. A different provider's signature then fails to decrypt.
// Opt in per launch: deleting valid signatures can break reasoning continuity.
const stripThinkingSignaturesEnv = "CCWRAP_STRIP_THINKING_SIGNATURES"

// ThinkingSignatureHint returns the recovery option only for an eligible
// route not already stripping signatures.
func ThinkingSignatureHint(logical, provider string) string {
	if !canStripThinkingSignatures(logical, provider) || envEnabled(stripThinkingSignaturesEnv) {
		return ""
	}
	return "The gateway couldn't decrypt prior reasoning. Start a fresh conversation or relaunch with " + stripThinkingSignaturesEnv + "=1 to omit history signatures (may lose reasoning continuity)."
}

func canStripThinkingSignatures(logical, provider string) bool {
	return isClaudeModel(logical) && provider != "" && !isClaudeModel(provider)
}

// Keep the block, including an empty thinking string, and the order and types
// of its siblings. In particular, don't touch signatures in tool arguments.
func stripThinkingSignatures(obj map[string]json.RawMessage) {
	raw := obj["messages"]
	key := []byte(`"signature"`)
	if !bytes.Contains(raw, key) {
		return
	}
	var messages []json.RawMessage
	if json.Unmarshal(raw, &messages) != nil {
		return
	}
	changed := false
	for i, msg := range messages {
		if !bytes.Contains(msg, key) {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(msg, &fields) != nil || string(fields["role"]) != `"assistant"` {
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(fields["content"], &blocks) != nil {
			continue
		}
		edited := false
		for j, block := range blocks {
			if !bytes.Contains(block, key) {
				continue
			}
			var b map[string]json.RawMessage
			if json.Unmarshal(block, &b) != nil || string(b["type"]) != `"thinking"` || b["signature"] == nil {
				continue
			}
			delete(b, "signature")
			blocks[j], _ = json.Marshal(b)
			edited = true
		}
		if edited {
			fields["content"], _ = json.Marshal(blocks)
			messages[i], _ = json.Marshal(fields)
			changed = true
		}
	}
	if changed {
		obj["messages"], _ = json.Marshal(messages)
	}
}
