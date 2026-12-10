use crate::app::Tab;
use crate::model::Node;
use eframe::egui;

/// Input fields or sections that a checklist remediation link may focus without
/// issuing any backend request.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FocusTarget {
    CapabilityPath,
    CapabilitySource,
    ContractPath,
    DiscoveryTask,
    ExportPath,
    TracePath,
}

/// Non-mutating UI navigation triggered by a readiness checklist remediation link.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RemediationTarget {
    SwitchTab(Tab),
    FocusField(FocusTarget),
}

/// Clickable remediation link displayed next to an unmet prerequisite.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RemediationLink {
    pub label: String,
    pub target: RemediationTarget,
}

impl RemediationLink {
    pub fn switch_tab(label: impl Into<String>, tab: Tab) -> Self {
        Self {
            label: label.into(),
            target: RemediationTarget::SwitchTab(tab),
        }
    }

    pub fn focus_field(label: impl Into<String>, field: FocusTarget) -> Self {
        Self {
            label: label.into(),
            target: RemediationTarget::FocusField(field),
        }
    }
}

/// A single prerequisite row in a readiness checklist.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PrerequisiteItem {
    pub label: String,
    pub satisfied: bool,
    pub remediation: Option<RemediationLink>,
}

impl PrerequisiteItem {
    pub fn new(
        satisfied: bool,
        satisfied_label: impl Into<String>,
        unmet_label: impl Into<String>,
        remediation: Option<RemediationLink>,
    ) -> Self {
        Self {
            label: if satisfied {
                satisfied_label.into()
            } else {
                unmet_label.into()
            },
            satisfied,
            remediation: if satisfied { None } else { remediation },
        }
    }
}

/// Structured readiness checklist rendered above multi-condition primary actions.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReadinessChecklist {
    pub title: String,
    pub items: Vec<PrerequisiteItem>,
}

impl ReadinessChecklist {
    pub fn new(title: impl Into<String>, items: Vec<PrerequisiteItem>) -> Self {
        Self {
            title: title.into(),
            items,
        }
    }

    pub fn met_count(&self) -> usize {
        self.items.iter().filter(|item| item.satisfied).count()
    }

    pub fn total_count(&self) -> usize {
        self.items.len()
    }

    pub fn is_ready(&self) -> bool {
        self.items.iter().all(|item| item.satisfied)
    }

    pub fn disabled_tooltip(&self) -> String {
        let missing: Vec<&str> = self
            .items
            .iter()
            .filter(|item| !item.satisfied)
            .map(|item| item.label.as_str())
            .collect();
        if missing.is_empty() {
            format!("{} is ready.", self.title)
        } else {
            format!("Resolve before continuing:\n• {}", missing.join("\n• "))
        }
    }

    /// Renders the checklist card. Automatically expands when blockers exist and
    /// collapses to a single-line `Ready` summary when all checks pass.
    pub fn ui(&self, ui: &mut egui::Ui) -> Option<RemediationTarget> {
        let dark = ui.visuals().dark_mode;
        let primary = if dark {
            egui::Color32::from_rgb(161, 201, 255)
        } else {
            egui::Color32::from_rgb(28, 86, 142)
        };
        let warning = if dark {
            egui::Color32::from_rgb(243, 190, 92)
        } else {
            egui::Color32::from_rgb(142, 101, 1)
        };
        let muted = if dark {
            egui::Color32::from_rgb(185, 192, 202)
        } else {
            egui::Color32::from_rgb(66, 71, 80)
        };
        let card_bg = if dark {
            ui.visuals().faint_bg_color
        } else {
            egui::Color32::WHITE
        };
        let header_bg = if dark {
            ui.visuals().extreme_bg_color
        } else {
            egui::Color32::from_rgb(240, 244, 250)
        };
        let border_color = if dark {
            ui.visuals().widgets.noninteractive.bg_stroke.color
        } else {
            egui::Color32::from_rgb(194, 199, 209)
        };

        let met = self.met_count();
        let total = self.total_count();

        if self.is_ready() {
            egui::Frame::new()
                .fill(header_bg)
                .stroke(egui::Stroke::new(1.0, border_color))
                .corner_radius(egui::CornerRadius::same(6))
                .inner_margin(egui::Margin::symmetric(10, 6))
                .show(ui, |ui| {
                    ui.horizontal(|ui| {
                        ui.label(egui::RichText::new("✓").color(primary).strong());
                        ui.label(
                            egui::RichText::new(format!(
                                "{} · Ready ({met} of {total} checks passed)",
                                self.title
                            ))
                            .strong(),
                        );
                    });
                });
            return None;
        }

        let mut triggered = None;
        egui::Frame::new()
            .fill(card_bg)
            .stroke(egui::Stroke::new(1.0, border_color))
            .corner_radius(egui::CornerRadius::same(6))
            .inner_margin(egui::Margin::same(0))
            .show(ui, |ui| {
                egui::Frame::new()
                    .fill(header_bg)
                    .corner_radius(egui::CornerRadius {
                        nw: 6,
                        ne: 6,
                        sw: 0,
                        se: 0,
                    })
                    .inner_margin(egui::Margin::symmetric(10, 7))
                    .show(ui, |ui| {
                        ui.horizontal(|ui| {
                            ui.label(
                                egui::RichText::new(format!(
                                    "{} · {met} of {total} met",
                                    self.title
                                ))
                                .strong(),
                            );
                            ui.with_layout(
                                egui::Layout::right_to_left(egui::Align::Center),
                                |ui| {
                                    ui.label(
                                        egui::RichText::new("Pre-flight verification")
                                            .small()
                                            .color(muted),
                                    );
                                },
                            );
                        });
                    });

                ui.add_space(2.0);
                egui::Frame::new()
                    .inner_margin(egui::Margin::symmetric(10, 6))
                    .show(ui, |ui| {
                        for (index, item) in self.items.iter().enumerate() {
                            if index > 0 {
                                ui.separator();
                            }
                            ui.horizontal(|ui| {
                                if item.satisfied {
                                    ui.label(egui::RichText::new("✓").color(primary).strong());
                                } else {
                                    ui.label(egui::RichText::new("⚠").color(warning).strong());
                                }
                                ui.label(&item.label);
                                if let Some(link) = &item.remediation {
                                    ui.with_layout(
                                        egui::Layout::right_to_left(egui::Align::Center),
                                        |ui| {
                                            let button = egui::Button::new(
                                                egui::RichText::new(&link.label)
                                                    .color(primary)
                                                    .strong(),
                                            )
                                            .frame(false);
                                            if ui.add(button).clicked() {
                                                triggered = Some(link.target);
                                            }
                                        },
                                    );
                                }
                            });
                        }
                    });
            });
        triggered
    }
}

/// Returns true if a captured accessibility node can be targeted by the given
/// manual takeover action mode, matching the coordinator validation rules in
/// `Workbench::human_action`.
pub fn is_node_compatible(node: &Node, human_kind: &str) -> bool {
    if !node.enabled {
        return false;
    }
    if !node.actions.iter().any(|action| action == human_kind) {
        return false;
    }
    if human_kind == "set_value" && !node.editable {
        return false;
    }
    true
}

/// Returns user-facing capability badges (`press`, `editable`) for a captured
/// accessibility node.
pub fn node_capability_badges(node: &Node) -> Vec<&'static str> {
    let mut badges = Vec::new();
    if node.actions.iter().any(|action| action == "press") {
        badges.push("press");
    }
    if node.editable {
        badges.push("editable");
    }
    badges
}

/// Formats a captured control for display in the filtered manual takeover picker.
pub fn format_takeover_node(node: &Node) -> String {
    let badges = node_capability_badges(node);
    if badges.is_empty() {
        format!("{}: {} [{}]", node.role, node.name, node.id)
    } else {
        format!(
            "{}: {} [{}] · {}",
            node.role,
            node.name,
            node.id,
            badges.join(", ")
        )
    }
}

#[cfg(test)]
mod tests {
    use super::{
        PrerequisiteItem, ReadinessChecklist, format_takeover_node, is_node_compatible,
        node_capability_badges,
    };
    use crate::model::Node;

    fn node(enabled: bool, editable: bool, actions: &[&str]) -> Node {
        Node {
            id: "node-1".into(),
            role: "text_field".into(),
            name: "Amount".into(),
            value: None,
            enabled,
            editable,
            actions: actions.iter().map(|s| (*s).into()).collect(),
            native_path: Vec::new(),
            identifier: None,
            bounds: None,
        }
    }

    #[test]
    fn node_compatibility_enforces_enabled_action_and_editable_rules() {
        let press_only = node(true, false, &["press"]);
        assert!(is_node_compatible(&press_only, "press"));
        assert!(!is_node_compatible(&press_only, "set_value"));
        assert_eq!(node_capability_badges(&press_only), vec!["press"]);
        assert_eq!(
            format_takeover_node(&press_only),
            "text_field: Amount [node-1] · press"
        );

        let editable_field = node(true, true, &["set_value", "press"]);
        assert!(is_node_compatible(&editable_field, "set_value"));
        assert!(is_node_compatible(&editable_field, "press"));
        assert_eq!(
            node_capability_badges(&editable_field),
            vec!["press", "editable"]
        );
        assert_eq!(
            format_takeover_node(&editable_field),
            "text_field: Amount [node-1] · press, editable"
        );

        let readonly_field = node(true, false, &["set_value"]);
        assert!(!is_node_compatible(&readonly_field, "set_value"));

        let disabled = node(false, true, &["press", "set_value"]);
        assert!(!is_node_compatible(&disabled, "press"));
        assert!(!is_node_compatible(&disabled, "set_value"));
    }

    #[test]
    fn readiness_checklist_tooltip_lists_only_unmet_items() {
        let checklist = ReadinessChecklist::new(
            "Run readiness",
            vec![
                PrerequisiteItem::new(true, "Compiled", "Needs compilation", None),
                PrerequisiteItem::new(
                    false,
                    "Contract set",
                    "Acceptance contract path is empty",
                    None,
                ),
            ],
        );
        assert_eq!(checklist.met_count(), 1);
        assert_eq!(checklist.total_count(), 2);
        assert!(!checklist.is_ready());
        assert_eq!(
            checklist.disabled_tooltip(),
            "Resolve before continuing:\n• Acceptance contract path is empty"
        );
    }
}
