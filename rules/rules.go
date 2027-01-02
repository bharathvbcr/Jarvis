// Package rules embeds canonical, compile-time versioned rulesets shared
// between Go and Rust components so untrusted workspace edits cannot weaken
// safety checks at runtime.
package rules

import _ "embed"

//go:embed ui_risk_v1.json
var uiRiskV1JSON []byte

//go:embed ui_risk_v1.schema.json
var uiRiskV1SchemaJSON []byte

//go:embed ui_risk_v1.golden.json
var uiRiskV1GoldenJSON []byte

// UIRiskV1 returns a defensive copy of the embedded ui_risk_v1.json ruleset.
func UIRiskV1() []byte {
	return append([]byte(nil), uiRiskV1JSON...)
}

// UIRiskV1Schema returns a defensive copy of the embedded ui_risk_v1.schema.json.
func UIRiskV1Schema() []byte {
	return append([]byte(nil), uiRiskV1SchemaJSON...)
}

// UIRiskV1Golden returns a defensive copy of the embedded ui_risk_v1.golden.json corpus.
func UIRiskV1Golden() []byte {
	return append([]byte(nil), uiRiskV1GoldenJSON...)
}
