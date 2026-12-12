use crate::model::Node;
use eframe::egui;

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct ActionGate {
    pub(crate) blockers: Vec<String>,
}

impl ActionGate {
    pub(crate) fn new(blockers: Vec<String>) -> Self {
        Self { blockers }
    }

    pub(crate) fn enabled(&self) -> bool {
        self.blockers.is_empty()
    }

    pub(crate) fn tooltip_text(&self) -> String {
        if self.blockers.is_empty() {
            return String::new();
        }
        format!("Missing prerequisites: {}", self.blockers.join(", "))
    }

    pub(crate) fn inline_hint(&self, action_prefix: Option<&str>) -> String {
        if self.blockers.is_empty() {
            return String::new();
        }
        let joined = join_plain_language(&self.blockers);
        match action_prefix {
            Some(action) => format!("{action} blocked: {joined}."),
            None => format!("Blocked: {joined}."),
        }
    }
}

fn join_plain_language(items: &[String]) -> String {
    match items {
        [] => String::new(),
        [only] => only.clone(),
        [first, second] => format!("{first} and {second}"),
        [head @ .., last] => format!("{}, and {last}", head.join(", ")),
    }
}

pub(crate) fn gated_button(ui: &mut egui::Ui, label: &str, gate: &ActionGate) -> egui::Response {
    let response = gated_button_in_row(ui, label, gate, true);
    gate_hint(ui, None, gate);
    response
}

pub(crate) fn gated_button_in_row(
    ui: &mut egui::Ui,
    label: &str,
    gate: &ActionGate,
    available: bool,
) -> egui::Response {
    let response = ui.add_enabled(available && gate.enabled(), egui::Button::new(label));
    if gate.enabled() {
        response
    } else {
        response.on_disabled_hover_text(gate.tooltip_text())
    }
}

pub(crate) fn gate_hint(ui: &mut egui::Ui, action_prefix: Option<&str>, gate: &ActionGate) {
    if !gate.enabled() {
        ui.add(
            egui::Label::new(
                egui::RichText::new(gate.inline_hint(action_prefix))
                    .small()
                    .weak(),
            )
            .wrap(),
        );
    }
}

pub(crate) fn promote_revision(
    current_compilation: bool,
    capability_path_empty: bool,
) -> ActionGate {
    let mut blockers = Vec::new();
    if !current_compilation {
        blockers.push("compile the current capability source".into());
    }
    if capability_path_empty {
        blockers.push("register the compiled revision first".into());
    }
    ActionGate::new(blockers)
}

pub(crate) struct StartRunGateInput {
    pub(crate) current_compilation: bool,
    pub(crate) capability_path_empty: bool,
    pub(crate) contract_path_empty: bool,
    pub(crate) desktop_owner_active: bool,
    pub(crate) run_start_busy: bool,
    pub(crate) discovery_finished: bool,
    pub(crate) active_run_unfinished: bool,
}

pub(crate) fn start_native_run(input: StartRunGateInput) -> ActionGate {
    let mut blockers = Vec::new();
    if !input.current_compilation {
        blockers.push("compile the current capability source".into());
    }
    if input.capability_path_empty {
        blockers.push("register the compiled revision".into());
    }
    if input.contract_path_empty {
        blockers.push("provide an acceptance contract path".into());
    }
    if input.desktop_owner_active {
        blockers.push("wait for the active desktop session to release input".into());
    }
    if input.run_start_busy {
        blockers.push("wait for the pending run launch request to finish".into());
    }
    if !input.discovery_finished {
        blockers.push("wait for the active discovery session to finish".into());
    }
    if input.active_run_unfinished {
        blockers.push("wait for the current run to finish".into());
    }
    ActionGate::new(blockers)
}

pub(crate) fn generate_go_binding(
    current_compilation: bool,
    capability_path_empty: bool,
) -> ActionGate {
    let mut blockers = Vec::new();
    if !current_compilation {
        blockers.push("compile the current capability source".into());
    }
    if capability_path_empty {
        blockers.push("register the compiled revision first".into());
    }
    ActionGate::new(blockers)
}

pub(crate) struct AssistedRecoveryGateInput<'a> {
    pub(crate) ready: bool,
    pub(crate) snapshot_valid: bool,
    pub(crate) run_assisted: bool,
    pub(crate) assistance_status: &'a str,
    pub(crate) assist_busy: bool,
    pub(crate) control_in_flight: bool,
}

pub(crate) fn assisted_recovery(input: AssistedRecoveryGateInput<'_>) -> ActionGate {
    let mut blockers = Vec::new();
    if !input.ready {
        blockers.push("reconnect to the local backend".into());
    }
    if !input.snapshot_valid {
        blockers.push("wait for a fresh session snapshot".into());
    }
    if !input.run_assisted {
        blockers.push("enable assisted recovery before starting this run".into());
    }
    if !input.assistance_status.is_empty() {
        if input.assistance_status == "running" {
            blockers.push("wait for assisted recovery to finish".into());
        } else {
            blockers.push("assisted recovery already ran for this session".into());
        }
    }
    if input.assist_busy || input.control_in_flight {
        blockers.push("wait for the in-flight request to finish".into());
    }
    ActionGate::new(blockers)
}

pub(crate) struct HumanActionGateInput<'a> {
    pub(crate) ready: bool,
    pub(crate) snapshot_valid: bool,
    pub(crate) control_in_flight: bool,
    pub(crate) action_kind: &'a str,
    pub(crate) compatible_count: usize,
    pub(crate) has_compatible_selection: bool,
}

pub(crate) fn human_action(input: HumanActionGateInput<'_>) -> ActionGate {
    let mut blockers = Vec::new();
    if !input.ready {
        blockers.push("reconnect to the local backend".into());
    }
    if !input.snapshot_valid {
        blockers.push("wait for a fresh session snapshot".into());
    }
    if input.control_in_flight {
        blockers.push("wait for the in-flight control request to finish".into());
    }
    if input.compatible_count == 0 {
        let message = match input.action_kind {
            "set_value" => "no editable controls in this capture support setting a value",
            "press" => "no enabled controls in this capture support pressing",
            _ => "no controls in this capture support this action",
        };
        blockers.push(message.into());
    } else if !input.has_compatible_selection {
        blockers.push("select a compatible target control".into());
    }
    ActionGate::new(blockers)
}

pub(crate) struct StartDiscoveryGateInput {
    pub(crate) gemini_configured: bool,
    pub(crate) task_empty: bool,
    pub(crate) discovery_finished: bool,
    pub(crate) active_run_unfinished: bool,
    pub(crate) discovery_start_busy: bool,
}

pub(crate) fn start_discovery(input: StartDiscoveryGateInput) -> ActionGate {
    let mut blockers = Vec::new();
    if !input.gemini_configured {
        blockers.push("configure the Gemini credential".into());
    }
    if input.task_empty {
        blockers.push("enter a discovery task description".into());
    }
    if !input.discovery_finished {
        blockers.push("wait for the current discovery session to finish".into());
    }
    if input.active_run_unfinished {
        blockers.push("wait for the active run to finish".into());
    }
    if input.discovery_start_busy {
        blockers.push("wait for the discovery launch request to finish".into());
    }
    ActionGate::new(blockers)
}

pub(crate) fn verify_evidence(
    run_selected: bool,
    snapshot_loaded: bool,
    run_finished: bool,
) -> ActionGate {
    let mut blockers = Vec::new();
    if !run_selected {
        blockers.push("select a finished run first".into());
    } else if !snapshot_loaded {
        blockers.push("wait for the selected run snapshot to load".into());
    } else if !run_finished {
        blockers.push("wait for the selected run to finish".into());
    }
    ActionGate::new(blockers)
}

pub(crate) fn export_evidence(
    run_selected: bool,
    snapshot_loaded: bool,
    run_finished: bool,
    export_path: &str,
) -> ActionGate {
    let mut blockers = verify_evidence(run_selected, snapshot_loaded, run_finished).blockers;
    if export_path.is_empty() {
        blockers.push("enter an export path ending in .zip".into());
    } else if !export_path.ends_with(".zip") {
        blockers.push("use a .zip file suffix for the export path".into());
    }
    ActionGate::new(blockers)
}

pub(crate) fn replay_trace(
    current_compilation: bool,
    capability_path_empty: bool,
    trace_path_empty: bool,
) -> ActionGate {
    let mut blockers = Vec::new();
    if !current_compilation {
        blockers.push("compile a capability in the Editor tab".into());
    }
    if capability_path_empty {
        blockers.push("register the compiled capability in the Editor tab".into());
    }
    if trace_path_empty {
        blockers.push("enter an offline trace path".into());
    }
    ActionGate::new(blockers)
}

pub(crate) fn node_supports_human_action(node: &Node, action_kind: &str) -> bool {
    if !node.enabled {
        return false;
    }
    if !node.actions.iter().any(|action| action == action_kind) {
        return false;
    }
    if action_kind == "set_value" && !node.editable {
        return false;
    }
    true
}

pub(crate) fn compatible_human_nodes<'a>(nodes: &'a [Node], action_kind: &str) -> Vec<&'a Node> {
    nodes
        .iter()
        .filter(|node| node_supports_human_action(node, action_kind))
        .collect()
}

pub(crate) fn node_capability_badges(node: &Node) -> Vec<&'static str> {
    let mut badges = Vec::new();
    if node.actions.iter().any(|action| action == "press") {
        badges.push("[press]");
    }
    if node.editable {
        badges.push("[editable]");
    }
    badges
}

pub(crate) fn format_takeover_node_label(node: &Node) -> String {
    let badges = node_capability_badges(node);
    if badges.is_empty() {
        format!("{}: {} ({})", node.role, node.name, node.id)
    } else {
        format!(
            "{}: {} ({}) {}",
            node.role,
            node.name,
            node.id,
            badges.join(" ")
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn node(
        id: &str,
        role: &str,
        name: &str,
        enabled: bool,
        editable: bool,
        actions: &[&str],
    ) -> Node {
        Node {
            id: id.into(),
            role: role.into(),
            name: name.into(),
            value: None,
            enabled,
            editable,
            actions: actions.iter().map(|s| (*s).into()).collect(),
            native_path: Vec::new(),
            identifier: None,
            parent: None,
            bounds: None,
        }
    }

    #[test]
    fn plain_language_formatting_handles_one_two_and_many_blockers() {
        let one = ActionGate::new(vec!["register the compiled revision first".into()]);
        assert_eq!(
            one.inline_hint(None),
            "Blocked: register the compiled revision first."
        );
        assert_eq!(
            one.inline_hint(Some("Promote revision")),
            "Promote revision blocked: register the compiled revision first."
        );
        assert_eq!(
            one.tooltip_text(),
            "Missing prerequisites: register the compiled revision first"
        );

        let two = ActionGate::new(vec![
            "register the compiled revision".into(),
            "provide an acceptance contract path".into(),
        ]);
        assert_eq!(
            two.inline_hint(None),
            "Blocked: register the compiled revision and provide an acceptance contract path."
        );
        assert_eq!(
            two.tooltip_text(),
            "Missing prerequisites: register the compiled revision, provide an acceptance contract path"
        );

        let three = ActionGate::new(vec!["first".into(), "second".into(), "third".into()]);
        assert_eq!(
            three.inline_hint(None),
            "Blocked: first, second, and third."
        );
    }

    #[test]
    fn takeover_filter_enforces_enabled_action_and_editable_rules() {
        let press_btn = node("n1", "button", "Submit", true, false, &["press"]);
        let readonly_field = node("n2", "text_field", "Balance", true, false, &["set_value"]);
        let editable_field = node(
            "n3",
            "text_field",
            "Member ID",
            true,
            true,
            &["press", "set_value"],
        );
        let disabled_btn = node("n4", "button", "Disabled", false, false, &["press"]);
        let nodes = vec![press_btn, readonly_field, editable_field, disabled_btn];

        let pressable = compatible_human_nodes(&nodes, "press");
        assert_eq!(
            pressable.iter().map(|n| n.id.as_str()).collect::<Vec<_>>(),
            vec!["n1", "n3"]
        );

        let settable = compatible_human_nodes(&nodes, "set_value");
        assert_eq!(
            settable.iter().map(|n| n.id.as_str()).collect::<Vec<_>>(),
            vec!["n3"]
        );

        assert_eq!(
            format_takeover_node_label(&nodes[0]),
            "button: Submit (n1) [press]"
        );
        assert_eq!(
            format_takeover_node_label(&nodes[2]),
            "text_field: Member ID (n3) [press] [editable]"
        );
    }

    #[test]
    fn start_native_run_blocks_while_a_run_is_unfinished() {
        let gate = start_native_run(StartRunGateInput {
            current_compilation: true,
            capability_path_empty: false,
            contract_path_empty: false,
            desktop_owner_active: false,
            run_start_busy: false,
            discovery_finished: true,
            active_run_unfinished: true,
        });
        assert_eq!(
            gate.blockers,
            vec!["wait for the current run to finish".to_string()]
        );
    }

    #[test]
    fn start_discovery_requires_gemini_credential_in_addition_to_other_prerequisites() {
        let ready = StartDiscoveryGateInput {
            gemini_configured: true,
            task_empty: false,
            discovery_finished: true,
            active_run_unfinished: false,
            discovery_start_busy: false,
        };
        assert!(start_discovery(ready).enabled());
        let blocked = start_discovery(StartDiscoveryGateInput {
            gemini_configured: false,
            task_empty: true,
            discovery_finished: true,
            active_run_unfinished: false,
            discovery_start_busy: false,
        });
        assert_eq!(
            blocked.inline_hint(None),
            "Blocked: configure the Gemini credential and enter a discovery task description."
        );
    }
}
