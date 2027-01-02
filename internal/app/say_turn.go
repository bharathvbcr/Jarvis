package app

import (
	"regexp"
	"strings"
)

// SayTurnClass categorizes a zero-call (text-only) planner response so the
// discovery loop can either retry narration once, route a risky confirmation
// ask to confirmation handling, or end cleanly as an asked handover.
type SayTurnClass string

const (
	SayTurnClarifyingQuestion SayTurnClass = "clarifying_question"
	SayTurnRefusal            SayTurnClass = "refusal"
	SayTurnConfirmation       SayTurnClass = "confirmation"
	SayTurnNarration          SayTurnClass = "narration"
	SayTurnOther              SayTurnClass = "other"
)

// HandoverKind identifies how a zero-call planner turn concluded.
type HandoverKind string

const (
	HandoverNone         HandoverKind = ""
	HandoverAsked        HandoverKind = "asked"
	HandoverConfirmation HandoverKind = "confirmation"
)

// PlannerHandover records the structured outcome of a zero-call planner turn.
type PlannerHandover struct {
	Kind               HandoverKind `json:"kind"`
	Class              SayTurnClass `json:"class"`
	Text               string       `json:"text"`
	RequiresSubmitGate bool         `json:"requires_submit_gate,omitempty"`
	NarrationRetries   int          `json:"narration_retries,omitempty"`
}

// narrationRetryFeedback is injected once as corrective tool feedback when the
// planner narrates mid-task progress without issuing a tool call or line command.
const narrationRetryFeedback = "You narrated progress without invoking a tool or line command. Either emit an action (observe, step, publish, click, wait, or done) or ask the user a clear question if you are blocked."

// All patterns use Go's RE2 engine (linear-time, no catastrophic backtracking).
var (
	// Risky/mutating action confirmation asks. Checked before generic clarifying
	// questions so "Should I proceed with submitting..." routes to confirmation.
	reConfirmAsk = regexp.MustCompile(`(?i)\b(?:should i (?:proceed|go ahead|continue|submit|confirm|delete|remove|transfer|send|create|purchase|pay|execute|apply)|do you want me to (?:proceed|submit|confirm|delete|remove|transfer|send|create|purchase|pay|execute|apply)|would you like me to (?:proceed|submit|confirm|delete|remove|transfer|send|create|purchase|pay|execute|apply)|are you sure you want|please confirm (?:before|if|whether|that you want)|confirm (?:before i|to proceed|whether i should)|shall i (?:proceed|submit|confirm|delete|transfer|send|go ahead)|ready to (?:submit|confirm|delete|transfer|send|proceed))\b`)

	// Refusals / inability / policy blocks.
	reRefusal = regexp.MustCompile(`(?i)\b(?:i cannot|i can't|i am unable to|i'm unable to|unable to (?:complete|proceed|perform|access|find|execute)|cannot (?:complete|proceed|perform|bypass|access)|not permitted|blocked by policy|against policy|i must decline|access denied|refusing to)\b`)

	// Clarifying questions (explicit question phrases or trailing question mark).
	reClarifyLead = regexp.MustCompile(`(?i)\b(?:could you (?:clarify|specify|tell me|provide)|can you (?:clarify|specify|tell me|provide)|please (?:clarify|specify|provide|let me know)|which [a-z0-9 _-]{1,40} should i|what [a-z0-9 _-]{1,40} (?:should i|would you like)|do you mean|which one|need more information)\b`)

	// Mid-task progress / intent narration without an actual tool or line call.
	reNarration = regexp.MustCompile(`(?i)(?:^(?:i'll|i will|let me|i am going to|i'm going to|now i'll|now i will|next,? i'll|next,? i will|now (?:clicking|pressing|opening|checking|looking|searching|filling|typing|navigating|waiting|observing)|proceeding to|moving on to|going to|checking|looking at|clicking|pressing|opening|searching|waiting for|step \d+\b)|(?:i'll|i will|let me|i'm going to) (?:now |next )?(?:click|press|open|check|look|search|fill|type|navigate|observe|wait|publish|try|verify|inspect|continue|proceed))`)
)

// ClassifySayTurn classifies a zero-call text-only planner response into
// confirmation, refusal, clarifying_question, narration, or other.
func ClassifySayTurn(text string) SayTurnClass {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return SayTurnNarration
	}
	if reConfirmAsk.MatchString(trimmed) {
		return SayTurnConfirmation
	}
	if reRefusal.MatchString(trimmed) {
		return SayTurnRefusal
	}
	if strings.Contains(trimmed, "?") || reClarifyLead.MatchString(trimmed) {
		return SayTurnClarifyingQuestion
	}
	if reNarration.MatchString(trimmed) {
		return SayTurnNarration
	}
	return SayTurnOther
}
