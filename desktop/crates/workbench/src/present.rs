use serde_json::Value;

/// Translates Manvi/Jarvis RPC operation names into plain-language operator labels.
pub fn op_label(op: &str) -> String {
    match op {
        "hello" => "Backend handshake".into(),
        "jarvis.catalog.list" => "Catalog refresh".into(),
        "jarvis.capability.read" => "Load capability".into(),
        "jarvis.capability.compile" => "Compile capability".into(),
        "jarvis.catalog.promote" => "Promote revision".into(),
        "jarvis.catalog.history" => "Promotion history".into(),
        "jarvis.run.start" => "Start native run".into(),
        "jarvis.run.list" => "Session list".into(),
        "jarvis.run.get" => "Run status".into(),
        "jarvis.run.control" => "Run control".into(),
        "jarvis.run.assist" => "Assisted recovery".into(),
        "jarvis.anchor.create" => "Visual anchor".into(),
        "jarvis.doctor" => "Diagnostics check".into(),
        "jarvis.job.get" => "Background job".into(),
        "jarvis.key.set" => "Gemini credential".into(),
        "jarvis.evidence.verify" => "Evidence verification".into(),
        "jarvis.evidence.export" => "Evidence export".into(),
        "jarvis.codegen" => "Go binding generation".into(),
        "jarvis.frame.get" => "Historical capture".into(),
        "jarvis.trace.load" => "Offline trace load".into(),
        "jarvis.trace.replay" => "Offline trace replay".into(),
        "jarvis.discovery.start" => "Start discovery".into(),
        "jarvis.discovery.get" => "Discovery status".into(),
        "jarvis.intervention.list" => "Interventions".into(),
        "jarvis.run.takeover" => "Human takeover".into(),
        "jarvis.run.handback" => "Return control".into(),
        "jarvis.run.act" => "Human action".into(),
        "jarvis.inputs.put" | "jarvis.inputs.list-keys" | "jarvis.inputs.get" => {
            "Saved inputs".into()
        }
        other => {
            let trimmed = other.strip_prefix("jarvis.").unwrap_or(other);
            humanize_token(&trimmed.replace('.', " "))
        }
    }
}

/// Translates workflow coordinator phases into plain-language labels.
pub fn phase_label(phase: &str) -> String {
    match phase {
        "" => "Unknown".into(),
        "admitted" => "Admitted".into(),
        "observing" => "Observing".into(),
        "awaiting_approval" => "Awaiting approval".into(),
        "executing" => "Executing".into(),
        "verifying" => "Verifying".into(),
        "paused" => "Paused".into(),
        "discovering" => "Discovering".into(),
        "completed" => "Completed".into(),
        "concluded" => "Concluded".into(),
        "cancelled" => "Cancelled".into(),
        "failed" => "Failed".into(),
        "outcome_unknown" => "Outcome unknown".into(),
        other => humanize_token(other),
    }
}

/// Translates asynchronous job statuses into plain-language status words.
pub fn job_status_label(status: &str) -> String {
    match status {
        "pending" => "pending".into(),
        "running" => "running".into(),
        "succeeded" => "completed".into(),
        "failed" => "failed".into(),
        "cancelled" => "cancelled".into(),
        "" => "unknown".into(),
        other => humanize_token(other).to_lowercase(),
    }
}

/// Canonical `(backend_token, plain_label)` pairs for timeline record kinds.
pub const KNOWN_RECORD_KINDS: &[(&str, &str)] = &[
    ("observation", "Observation"),
    ("event", "Event"),
    ("control_refused", "Control refused"),
    ("action", "Action"),
    ("receipt", "Receipt"),
    ("intervention", "Intervention"),
    ("human_action", "Human action"),
    ("recovery", "Recovery"),
];

/// Canonical `(backend_token, plain_label)` pairs for timeline record stages.
pub const KNOWN_RECORD_STAGES: &[(&str, &str)] = &[
    ("before", "Before"),
    ("after", "After"),
    ("action", "Action"),
    ("discovery_capture", "Discovery capture"),
    ("outcome_reconciliation", "Reconciliation"),
    ("human_capture", "Human capture"),
];

/// Canonical `(backend_token, plain_label)` pairs for timeline record actors.
pub const KNOWN_RECORD_ACTORS: &[(&str, &str)] = &[
    ("system", "System"),
    ("automation", "Automation"),
    ("human", "Human"),
    ("coordinator", "Coordinator"),
    ("discovery", "Discovery"),
    ("model_recovery", "Assisted recovery"),
    ("agent", "Agent"),
];

/// Maps a raw stage token to its canonical backend filter token.
pub fn canonical_stage_filter(stage: &str) -> &str {
    match stage {
        "observe" | "before" => "before",
        "observe_after" | "after" => "after",
        "action" | "dispatch" => "action",
        other => other,
    }
}

/// Maps a raw actor token to its canonical backend filter token.
pub fn canonical_actor_filter(actor: &str) -> &str {
    match actor {
        "" | "system" => "system",
        other => other,
    }
}

/// Translates timeline record kinds into plain-language labels.
pub fn record_kind_label(kind: &str) -> String {
    match kind {
        "" => "Record".into(),
        "observation" => "Observation".into(),
        "event" => "Event".into(),
        "control_refused" => "Control refused".into(),
        "action" => "Action".into(),
        "receipt" => "Receipt".into(),
        "intervention" => "Intervention".into(),
        "human_action" => "Human action".into(),
        "recovery" => "Recovery".into(),
        other => humanize_token(other),
    }
}

/// Translates timeline record stages into plain-language labels.
pub fn record_stage_label(stage: &str) -> String {
    match stage {
        "" => String::new(),
        "observe" | "before" => "Before".into(),
        "observe_after" | "after" => "After".into(),
        "action" | "dispatch" => "Action".into(),
        "discovery_capture" => "Discovery capture".into(),
        "outcome_reconciliation" => "Reconciliation".into(),
        "human_capture" => "Human capture".into(),
        other => humanize_token(other),
    }
}

/// Translates timeline record actors into plain-language labels.
pub fn actor_label(actor: &str) -> String {
    match actor {
        "" => "System".into(),
        "automation" => "Automation".into(),
        "human" => "Human".into(),
        "coordinator" => "Coordinator".into(),
        "discovery" => "Discovery".into(),
        "model_recovery" => "Assisted recovery".into(),
        "agent" => "Agent".into(),
        other => humanize_token(other),
    }
}

/// Translates evidence and criterion verdicts into plain-language labels.
pub fn verdict_label(verdict: &str) -> String {
    match verdict {
        "" => "Unknown".into(),
        "passed" => "Passed".into(),
        "failed" => "Failed".into(),
        "incomplete" => "Incomplete".into(),
        "unavailable" => "Unavailable".into(),
        other => humanize_token(other),
    }
}

/// Translates qualification states into plain-language badge labels.
pub fn qualification_label(qualification: &str) -> String {
    match qualification {
        "" => "Unknown".into(),
        "not_tested" => "Not Tested".into(),
        "passed" | "qualified" => "Qualified".into(),
        "failed" => "Failed".into(),
        "blocked" => "Blocked".into(),
        other => humanize_token(other),
    }
}

/// Formats OS platform and CPU architecture into a readable label (e.g., "macOS arm64").
pub fn platform_label(platform: &str, architecture: &str) -> String {
    let os = match platform {
        "darwin" => "macOS".into(),
        "linux" => "Linux".into(),
        "windows" => "Windows".into(),
        "" => "Unknown platform".into(),
        other => humanize_token(other),
    };
    if architecture.is_empty() {
        os
    } else {
        format!("{os} {architecture}")
    }
}

/// Formats a SHA-256 digest into a concise 12-character prefix for tables and summaries.
pub fn short_sha(sha: &str) -> String {
    if sha.is_empty() {
        "—".into()
    } else if sha.len() > 12 {
        sha[..12].into()
    } else {
        sha.into()
    }
}

/// Formats a typed Manvi workflow value or generic JSON value into a readable inline string.
pub fn typed_value_summary(value: &Value) -> String {
    if let Some(obj) = value.as_object()
        && let Some(kind) = obj.get("type").and_then(Value::as_str)
    {
        match kind {
            "string" => {
                if let Some(text) = obj.get("text").and_then(Value::as_str) {
                    return text.into();
                }
            }
            "boolean" => {
                if let Some(flag) = obj.get("boolean").and_then(Value::as_bool) {
                    return if flag { "true" } else { "false" }.into();
                }
            }
            "integer" => {
                if let Some(n) = obj.get("integer").and_then(Value::as_i64) {
                    return n.to_string();
                }
            }
            "money" => {
                if let Some(n) = obj.get("integer").and_then(Value::as_i64) {
                    let currency = obj.get("currency").and_then(Value::as_str).unwrap_or("");
                    if currency.is_empty() {
                        return format!("{n} (minor units)");
                    }
                    return format!("{n} {currency} (minor units)");
                }
            }
            _ => {}
        }
    }
    match value {
        Value::Null => "—".into(),
        Value::Bool(flag) => {
            if *flag {
                "true".into()
            } else {
                "false".into()
            }
        }
        Value::Number(num) => num.to_string(),
        Value::String(s) => s.clone(),
        other => serde_json::to_string(other).unwrap_or_else(|_| "—".into()),
    }
}

/// Converts a snake_case or kebab-case identifier into sentence-cased plain language.
pub fn humanize_token(token: &str) -> String {
    let cleaned = token.replace(['_', '-'], " ");
    let collapsed: Vec<&str> = cleaned.split_whitespace().collect();
    if collapsed.is_empty() {
        return String::new();
    }
    let joined = collapsed.join(" ");
    let mut chars = joined.chars();
    match chars.next() {
        Some(first) => first.to_uppercase().collect::<String>() + chars.as_str(),
        None => String::new(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn rpc_operations_never_leak_raw_prefix() {
        for op in [
            "hello",
            "jarvis.doctor",
            "jarvis.catalog.list",
            "jarvis.catalog.history",
            "jarvis.evidence.verify",
            "jarvis.evidence.export",
            "jarvis.trace.load",
            "jarvis.trace.replay",
            "jarvis.discovery.start",
            "jarvis.discovery.get",
            "jarvis.run.control",
            "jarvis.anchor.create",
            "jarvis.frame.get",
            "jarvis.unknown.future_op",
        ] {
            let label = op_label(op);
            assert!(
                !label.contains("jarvis."),
                "leaked prefix for {op}: {label}"
            );
            assert!(!label.contains('_'), "leaked underscore for {op}: {label}");
        }
        assert_eq!(op_label("jarvis.doctor"), "Diagnostics check");
        assert_eq!(op_label("jarvis.evidence.verify"), "Evidence verification");
    }

    #[test]
    fn coordinator_phases_never_leak_snake_case() {
        assert_eq!(phase_label("awaiting_approval"), "Awaiting approval");
        assert_eq!(phase_label("outcome_unknown"), "Outcome unknown");
        assert_eq!(phase_label("admitted"), "Admitted");
        assert_eq!(phase_label("cancelled"), "Cancelled");
        assert_eq!(phase_label("custom_future_phase"), "Custom future phase");
    }

    #[test]
    fn timeline_tokens_translate_cleanly() {
        assert_eq!(record_kind_label("control_refused"), "Control refused");
        assert_eq!(record_stage_label("observe"), "Before");
        assert_eq!(record_stage_label("observe_after"), "After");
        assert_eq!(
            record_stage_label("outcome_reconciliation"),
            "Reconciliation"
        );
        assert_eq!(actor_label("model_recovery"), "Assisted recovery");
        assert_eq!(actor_label(""), "System");

        for &(token, label) in KNOWN_RECORD_KINDS {
            assert_eq!(record_kind_label(token), label);
        }
        for &(token, label) in KNOWN_RECORD_STAGES {
            assert_eq!(record_stage_label(token), label);
        }
        for &(token, label) in KNOWN_RECORD_ACTORS {
            assert_eq!(actor_label(token), label);
        }
        assert_eq!(canonical_stage_filter("observe"), "before");
        assert_eq!(canonical_stage_filter("before"), "before");
        assert_eq!(canonical_stage_filter("observe_after"), "after");
        assert_eq!(canonical_stage_filter("after"), "after");
        assert_eq!(canonical_stage_filter("dispatch"), "action");
        assert_eq!(canonical_stage_filter("action"), "action");
        assert_eq!(canonical_stage_filter("custom_stage"), "custom_stage");
        assert_eq!(canonical_actor_filter(""), "system");
        assert_eq!(canonical_actor_filter("system"), "system");
        assert_eq!(canonical_actor_filter("operator"), "operator");
    }

    #[test]
    fn typed_values_format_for_operators() {
        assert_eq!(
            typed_value_summary(&json!({"type":"money","integer":125000,"currency":"USD"})),
            "125000 USD (minor units)"
        );
        assert_eq!(
            typed_value_summary(&json!({"type":"string","text":"$4,210.00"})),
            "$4,210.00"
        );
        assert_eq!(
            typed_value_summary(&json!({"type":"boolean","boolean":true})),
            "true"
        );
    }
}
