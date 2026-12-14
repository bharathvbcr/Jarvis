//! Structured editing of the canonical document. These forms never certify an
//! artifact: every change invalidates compilation and goes back to Manvi.
use eframe::egui;
use jarvis_desktop_ui::editable_text;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

#[derive(Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Document {
    schema_version: u32,
    id: String,
    revision: String,
    application: String,
    #[serde(default)]
    description: String,
    #[serde(default)]
    parameters: Option<Vec<Parameter>>,
    targets: BTreeMap<String, Target>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    outputs: Vec<OutputDecl>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    outcomes: Vec<OutcomeDef>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    recoveries: Vec<Recovery>,
    steps: Vec<Step>,
    limits: Limits,
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Parameter {
    name: String,
    #[serde(rename = "type")]
    kind: String,
    #[serde(default)]
    sensitive: bool,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Target {
    #[serde(skip_serializing_if = "Option::is_none")]
    visual: Option<VisualAnchor>,
    #[serde(skip_serializing_if = "String::is_empty")]
    role: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    identifier: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    ancestor: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    strategies: Vec<Strategy>,
    #[serde(skip_serializing_if = "String::is_empty")]
    rationale: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    stability: String,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Strategy {
    #[serde(skip_serializing_if = "Option::is_none")]
    visual: Option<VisualAnchor>,
    #[serde(skip_serializing_if = "String::is_empty")]
    role: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    identifier: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    ancestor: String,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct OutputDecl {
    name: String,
    #[serde(rename = "type")]
    kind: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    currency: String,
    #[serde(default)]
    description: String,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct OutcomeDef {
    id: String,
    kind: String,
    #[serde(default)]
    description: String,
    #[serde(default)]
    outputs: Vec<String>,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Recovery {
    id: String,
    when: RecoveryWhen,
    action: RecoveryAction,
    max: u32,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct RecoveryWhen {
    target: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    predicate: Option<Predicate>,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct RecoveryAction {
    kind: String,
    target: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct PixelRect {
    pub x: u32,
    pub y: u32,
    pub width: u32,
    pub height: u32,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct PixelPoint {
    pub x: u32,
    pub y: u32,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct VisualAnchor {
    pub png_base64: String,
    pub sha256: String,
    pub width: u32,
    pub height: u32,
    pub frame_width: u32,
    pub frame_height: u32,
    pub window_width: f64,
    pub window_height: f64,
    pub scale: f64,
    pub search: PixelRect,
    pub click: PixelPoint,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct TypedValue {
    #[serde(rename = "type")]
    kind: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    text: String,
    #[serde(skip_serializing_if = "is_zero")]
    integer: i64,
    #[serde(skip_serializing_if = "is_false")]
    boolean: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    currency: String,
}
fn is_zero(value: &i64) -> bool {
    *value == 0
}
fn is_false(value: &bool) -> bool {
    !*value
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Reference {
    source: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    key: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    literal: Option<TypedValue>,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Predicate {
    op: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    expected: Option<Reference>,
}

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Step {
    id: String,
    kind: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    target: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    effect: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    input: Option<Reference>,
    #[serde(skip_serializing_if = "Option::is_none")]
    predicate: Option<Predicate>,
    #[serde(skip_serializing_if = "String::is_empty")]
    output: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    output_type: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    currency: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    outcome: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    next: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    otherwise: String,
}

#[derive(Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Limits {
    max_actions: u32,
    active_seconds: u32,
    observation_attempts: u32,
    intervention_seconds: u32,
}

impl Document {
    pub fn visual_anchor(&self, key: &str) -> Option<&VisualAnchor> {
        self.targets.get(key)?.visual.as_ref()
    }

    pub fn update_visual_anchor(
        &mut self,
        key: &str,
        search: PixelRect,
        click: PixelPoint,
    ) -> Result<(), String> {
        let visual = self
            .targets
            .get_mut(key)
            .and_then(|target| target.visual.as_mut())
            .ok_or_else(|| format!("Visual target `{key}` no longer exists."))?;
        visual.search = search;
        visual.click = click;
        Ok(())
    }

    pub fn insert_visual(&mut self, key: &str, visual: VisualAnchor) -> Result<(), String> {
        if key.is_empty()
            || key.len() > 96
            || self.targets.contains_key(key)
            || self.targets.len() >= 128
        {
            return Err(
                "Choose a new target key of at most 96 characters; the target limit is 128.".into(),
            );
        }
        self.targets.insert(
            key.into(),
            Target {
                visual: Some(visual),
                ..Default::default()
            },
        );
        Ok(())
    }

    pub fn insert_semantic_target(
        &mut self,
        key: &str,
        role: &str,
        name: &str,
        identifier: &str,
        ancestor: &str,
    ) -> Result<(), String> {
        if key.is_empty()
            || key.len() > 96
            || self.targets.contains_key(key)
            || self.targets.len() >= 128
        {
            return Err(
                "Choose a new target key of at most 96 characters; the target limit is 128.".into(),
            );
        }
        let role = role.trim();
        let name = name.trim();
        let identifier = identifier.trim();
        let ancestor = ancestor.trim();
        if role.is_empty() && name.is_empty() && identifier.is_empty() {
            return Err(
                "Picked node has no role, name, or identifier for a semantic target.".into(),
            );
        }
        let stability = if !identifier.is_empty() {
            "identifier"
        } else {
            "semantic"
        };
        self.targets.insert(
            key.into(),
            Target {
                strategies: vec![Strategy {
                    role: role.into(),
                    name: name.into(),
                    identifier: identifier.into(),
                    ancestor: ancestor.into(),
                    ..Default::default()
                }],
                rationale: "Picked from captured frame".into(),
                stability: stability.into(),
                ..Default::default()
            },
        );
        Ok(())
    }

    pub fn rename_target(&mut self, old: &str, new: &str) -> Result<(), String> {
        if new.is_empty() || new.len() > 96 || self.targets.contains_key(new) {
            return Err("Target keys must be unique, nonempty, and at most 96 characters.".into());
        }
        let Some(target) = self.targets.remove(old) else {
            return Err("Target to rename does not exist.".into());
        };
        self.targets.insert(new.into(), target);
        for step in &mut self.steps {
            if step.target == old {
                step.target = new.into();
            }
        }
        for recovery in &mut self.recoveries {
            if recovery.when.target == old {
                recovery.when.target = new.into();
            }
            if recovery.action.target == old {
                recovery.action.target = new.into();
            }
        }
        Ok(())
    }
    /// Only call for source that the canonical compiler has accepted. This
    /// parser is a lossless form adapter, not another compiler.
    pub fn from_compiled_source(source: &str) -> Result<Self, String> {
        Self::parse_bounded(source)
    }

    /// Losslessly parse an edited draft so structured forms stay synced with
    /// raw JSON. This never certifies a capability or satisfies compilation;
    /// backend `jarvis.capability.compile` remains required before invocation
    /// or promotion.
    pub fn try_parse_draft(source: &str) -> Result<Self, String> {
        Self::parse_bounded(source)
    }

    fn parse_bounded(source: &str) -> Result<Self, String> {
        if source.len() > 1024 * 1024 {
            return Err("Document exceeds 1 MiB.".into());
        }
        let document: Self = serde_json::from_str(source).map_err(|e| e.to_string())?;
        if document.steps.len() > 128
            || document.targets.len() > 128
            || document.parameters.as_ref().is_some_and(|p| p.len() > 128)
            || document.outputs.len() > 128
            || document.outcomes.len() > 64
            || document.recoveries.len() > 64
        {
            return Err("The editor supports at most 128 steps, targets, parameters and outputs; 64 outcomes and recoveries.".into());
        }
        Ok(document)
    }

    pub fn source(&self) -> Result<String, String> {
        let source = serde_json::to_string_pretty(self).map_err(|e| e.to_string())?;
        if source.len() > 1024 * 1024 {
            return Err("Edited document exceeds 1 MiB.".into());
        }
        Ok(source)
    }

    pub fn ui(&mut self, ui: &mut egui::Ui, open_anchor_studio: &mut Option<String>) -> bool {
        let before = self.source();
        ui.heading("Structured capability editor");
        ui.label("Edit the artifact using forms. Compile to validate types, targets, edges and policy before registration or execution.");
        egui::CollapsingHeader::new("Identity and limits")
            .default_open(true)
            .show(ui, |ui| {
                field(ui, "Capability ID", &mut self.id, 96);
                field(ui, "Revision", &mut self.revision, 512);
                field(ui, "Application", &mut self.application, 512);
                field(ui, "Description", &mut self.description, 4096);
                number(
                    ui,
                    "Maximum actions",
                    &mut self.limits.max_actions,
                    1..=1000,
                );
                number(
                    ui,
                    "Active seconds",
                    &mut self.limits.active_seconds,
                    1..=3600,
                );
                number(
                    ui,
                    "Observation attempts",
                    &mut self.limits.observation_attempts,
                    1..=5,
                );
                number(
                    ui,
                    "Intervention seconds",
                    &mut self.limits.intervention_seconds,
                    1..=3600,
                );
            });
        egui::CollapsingHeader::new("Parameters").show(ui, |ui| {
            let mut parameters = self.parameters.clone().unwrap_or_default();
            let previous = serde_json::to_string(&parameters).ok();
            let mut remove = None;
            for (index, parameter) in parameters.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        field(ui, "Parameter name", &mut parameter.name, 96);
                        choice(
                            ui,
                            "Parameter type",
                            &mut parameter.kind,
                            &["string", "integer", "money", "boolean"],
                        );
                        ui.checkbox(&mut parameter.sensitive, "Sensitive parameter");
                        if ui.button("Remove parameter").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                parameters.remove(index);
            }
            if ui
                .add_enabled(parameters.len() < 128, egui::Button::new("Add parameter"))
                .clicked()
            {
                parameters.push(Parameter {
                    name: unique("parameter", parameters.iter().map(|p| p.name.as_str())),
                    kind: "string".into(),
                    sensitive: true,
                });
            }
            if previous != serde_json::to_string(&parameters).ok() {
                self.parameters = Some(parameters);
            }
        });
        egui::CollapsingHeader::new("Targets").show(ui, |ui| {
            let mut remove = None;
            let mut rename = None;
            let keys: Vec<_> = self.targets.keys().cloned().collect();
            for key in keys {
                let target = self.targets.get_mut(&key).expect("key from map");
                ui.push_id(&key, |ui| {
                    ui.group(|ui| {
                        let draft_id = ui.scope_id().with("rename-draft");
                        let mut name = ui.data(|data| data.get_temp::<String>(draft_id)).unwrap_or_else(|| key.clone());
                        field(ui, "Target key", &mut name, 96);
                        ui.data_mut(|data| data.insert_temp(draft_id, name.clone()));
                        if name != key && ui.button("Apply target rename and update step/recovery references").clicked() { rename = Some((key.clone(), name)); }
                        if let Some(visual) = &mut target.visual {
                            ui.label("Visual anchor · exact pixels · human approval required");
                            ui.small(format!("Template {} · {}×{} pixels; frame {}×{}; scale {}", visual.sha256, visual.width, visual.height, visual.frame_width, visual.frame_height, visual.scale));
                            if ui.button("Open in Anchor Studio").clicked() {
                                *open_anchor_studio = Some(key.clone());
                            }
                            rect_ui(ui, "Search region", &mut visual.search, visual.frame_width, visual.frame_height);
                            number(ui, "Click X inside template", &mut visual.click.x, 0..=visual.width.saturating_sub(1));
                            number(ui, "Click Y inside template", &mut visual.click.y, 0..=visual.height.saturating_sub(1));
                            ui.label("Only click steps with business effect change can use this target. Text extraction requires an accessibility target.");
                        } else {
                            field(ui, "Rationale", &mut target.rationale, 512);
                            choice(ui, "Stability", &mut target.stability, &["", "semantic", "identifier", "visual"]);
                            if target.stability.is_empty() {
                                target.stability.clear();
                            }
                            let mut remove_strategy = None;
                            for (index, strategy) in target.strategies.iter_mut().enumerate() {
                                ui.push_id(index, |ui| {
                                    ui.group(|ui| {
                                        ui.label(format!("Strategy {}", index + 1));
                                        semantic_selector_ui(
                                            ui,
                                            &mut strategy.role,
                                            &mut strategy.name,
                                            &mut strategy.identifier,
                                            &mut strategy.ancestor,
                                        );
                                        if ui.button("Remove strategy").clicked() {
                                            remove_strategy = Some(index);
                                        }
                                    });
                                });
                            }
                            if let Some(index) = remove_strategy {
                                target.strategies.remove(index);
                            }
                            if ui
                                .add_enabled(
                                    target.strategies.len() < 8,
                                    egui::Button::new("Add strategy rung"),
                                )
                                .clicked()
                            {
                                target.strategies.push(Strategy {
                                    role: "button".into(),
                                    name: "Control".into(),
                                    ..Default::default()
                                });
                            }
                            if target.strategies.is_empty() {
                                ui.label("Flat selector (no ladder)");
                                semantic_selector_ui(
                                    ui,
                                    &mut target.role,
                                    &mut target.name,
                                    &mut target.identifier,
                                    &mut target.ancestor,
                                );
                            } else {
                                target.role.clear();
                                target.name.clear();
                                target.identifier.clear();
                                target.ancestor.clear();
                            }
                        }
                        if ui.button("Remove target").clicked() { remove = Some(key.clone()); }
                    });
                });
            }
            if let Some(key) = remove { self.targets.remove(&key); }
            if let Some((old, new)) = rename
                && let Err(error) = self.rename_target(&old, &new)
            {
                ui.colored_label(egui::Color32::RED, error);
            }
            if ui.add_enabled(self.targets.len() < 128, egui::Button::new("Add semantic target")).clicked() {
                self.targets.insert(
                    unique("target", self.targets.keys().map(String::as_str)),
                    Target {
                        strategies: vec![Strategy {
                            role: "button".into(),
                            name: "Control".into(),
                            ..Default::default()
                        }],
                        rationale: "Primary control".into(),
                        stability: "semantic".into(),
                        ..Default::default()
                    },
                );
            }
        });
        egui::CollapsingHeader::new("Outputs contract").show(ui, |ui| {
            let mut remove = None;
            for (index, output) in self.outputs.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        field(ui, "Output name", &mut output.name, 96);
                        choice(
                            ui,
                            "Output type",
                            &mut output.kind,
                            &["string", "integer", "money", "boolean"],
                        );
                        if output.kind == "money" {
                            field(ui, "Currency", &mut output.currency, 3);
                        } else {
                            output.currency.clear();
                        }
                        field(ui, "Description", &mut output.description, 512);
                        if ui.button("Remove output").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                self.outputs.remove(index);
            }
            if ui
                .add_enabled(self.outputs.len() < 128, egui::Button::new("Add output"))
                .clicked()
            {
                self.outputs.push(OutputDecl {
                    name: unique("output", self.outputs.iter().map(|o| o.name.as_str())),
                    kind: "string".into(),
                    description: "Observed value".into(),
                    ..Default::default()
                });
            }
        });
        egui::CollapsingHeader::new("Outcomes").show(ui, |ui| {
            let mut remove = None;
            for (index, outcome) in self.outcomes.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        field(ui, "Outcome ID", &mut outcome.id, 96);
                        choice(
                            ui,
                            "Outcome kind",
                            &mut outcome.kind,
                            &["success", "business"],
                        );
                        field(ui, "Description", &mut outcome.description, 512);
                        let joined = outcome.outputs.join(",");
                        let mut draft = joined.clone();
                        if field(ui, "Output names (comma-separated)", &mut draft, 512)
                            && draft != joined
                        {
                            outcome.outputs = draft
                                .split(',')
                                .map(str::trim)
                                .filter(|s| !s.is_empty())
                                .map(str::to_string)
                                .collect();
                        }
                        if ui.button("Remove outcome").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                self.outcomes.remove(index);
            }
            if ui
                .add_enabled(self.outcomes.len() < 64, egui::Button::new("Add outcome"))
                .clicked()
            {
                self.outcomes.push(OutcomeDef {
                    id: unique("outcome", self.outcomes.iter().map(|o| o.id.as_str())),
                    kind: "success".into(),
                    description: "Terminal outcome".into(),
                    outputs: Vec::new(),
                });
            }
        });
        egui::CollapsingHeader::new("Recoveries").show(ui, |ui| {
            let targets: Vec<_> = self.targets.keys().map(String::as_str).collect();
            let mut remove = None;
            for (index, recovery) in self.recoveries.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        field(ui, "Recovery ID", &mut recovery.id, 96);
                        choice(ui, "When target", &mut recovery.when.target, &targets);
                        predicate_ui(ui, "When predicate", &mut recovery.when.predicate);
                        choice(ui, "Action kind", &mut recovery.action.kind, &["press"]);
                        choice(ui, "Action target", &mut recovery.action.target, &targets);
                        number(ui, "Max applications", &mut recovery.max, 1..=8);
                        if ui.button("Remove recovery").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                self.recoveries.remove(index);
            }
            if ui
                .add_enabled(
                    self.recoveries.len() < 64,
                    egui::Button::new("Add recovery"),
                )
                .clicked()
            {
                let default_target = self.targets.keys().next().cloned().unwrap_or_default();
                self.recoveries.push(Recovery {
                    id: unique("recovery", self.recoveries.iter().map(|r| r.id.as_str())),
                    when: RecoveryWhen {
                        target: default_target.clone(),
                        predicate: Some(Predicate {
                            op: "exists".into(),
                            ..Default::default()
                        }),
                    },
                    action: RecoveryAction {
                        kind: "press".into(),
                        target: default_target,
                    },
                    max: 1,
                });
            }
        });
        egui::CollapsingHeader::new("Ordered steps")
            .default_open(true)
            .show(ui, |ui| {
                let targets: Vec<_> = self.targets.keys().map(String::as_str).collect();
                let mut remove = None;
                let mut move_step = None;
                let count = self.steps.len();
                for (index, step) in self.steps.iter_mut().enumerate() {
                    ui.push_id(index, |ui| {
                        egui::CollapsingHeader::new(format!(
                            "{}. {} · {}",
                            index + 1,
                            step.id,
                            step.kind
                        ))
                        .id_salt("step")
                        .show(ui, |ui| {
                            field(ui, "Step ID", &mut step.id, 96);
                            let previous_kind = step.kind.clone();
                            choice(
                                ui,
                                "Step kind",
                                &mut step.kind,
                                &[
                                    "press",
                                    "click",
                                    "set_value",
                                    "type_text",
                                    "scroll",
                                    "extract",
                                    "assert",
                                    "wait",
                                    "branch",
                                    "conclude",
                                ],
                            );
                            if step.kind != previous_kind {
                                if !matches!(
                                    step.kind.as_str(),
                                    "set_value" | "type_text" | "scroll"
                                ) {
                                    step.input = None;
                                }
                                if !matches!(step.kind.as_str(), "assert" | "wait" | "branch") {
                                    step.predicate = None;
                                }
                                if step.kind != "extract" {
                                    step.output.clear();
                                    step.output_type.clear();
                                    step.currency.clear();
                                }
                                if step.kind != "branch" {
                                    step.otherwise.clear();
                                }
                                if step.kind == "conclude" {
                                    step.target.clear();
                                    step.effect.clear();
                                    step.input = None;
                                    step.predicate = None;
                                    step.output.clear();
                                    step.output_type.clear();
                                    step.currency.clear();
                                    step.otherwise.clear();
                                    if step.outcome.is_empty() {
                                        step.outcome = self
                                            .outcomes
                                            .first()
                                            .map(|o| o.id.clone())
                                            .unwrap_or_else(|| "success".into());
                                    }
                                } else {
                                    step.outcome.clear();
                                    if matches!(
                                        step.kind.as_str(),
                                        "extract" | "assert" | "wait" | "branch"
                                    ) || step.effect.is_empty()
                                    {
                                        step.effect = "read".into();
                                    }
                                }
                            }
                            if step.kind == "conclude" {
                                let outcomes: Vec<_> =
                                    self.outcomes.iter().map(|o| o.id.as_str()).collect();
                                if outcomes.is_empty() {
                                    field(ui, "Outcome", &mut step.outcome, 96);
                                } else {
                                    choice(ui, "Outcome", &mut step.outcome, &outcomes);
                                }
                            } else {
                                choice(ui, "Target", &mut step.target, &targets);
                                choice(
                                    ui,
                                    "Business effect",
                                    &mut step.effect,
                                    &["read", "change"],
                                );
                            }
                            if matches!(step.kind.as_str(), "set_value" | "type_text" | "scroll") {
                                reference_ui(
                                    ui,
                                    "Input",
                                    step.input.get_or_insert_with(|| Reference {
                                        source: "input".into(),
                                        ..Default::default()
                                    }),
                                );
                            }
                            if matches!(step.kind.as_str(), "assert" | "wait" | "branch") {
                                predicate_ui(ui, "Predicate", &mut step.predicate);
                            }
                            if step.kind == "extract" {
                                field(ui, "Output name", &mut step.output, 96);
                                let previous_type = step.output_type.clone();
                                choice(
                                    ui,
                                    "Output type",
                                    &mut step.output_type,
                                    &["string", "integer", "money", "boolean"],
                                );
                                if step.output_type != previous_type && step.output_type != "money"
                                {
                                    step.currency.clear();
                                }
                                if step.output_type == "money" {
                                    field(ui, "Output currency", &mut step.currency, 3);
                                }
                            }
                            field(ui, "Next step (empty = sequential)", &mut step.next, 96);
                            if step.kind == "branch" {
                                field(ui, "Otherwise step", &mut step.otherwise, 96);
                            }
                            ui.horizontal(|ui| {
                                if ui
                                    .add_enabled(index > 0, egui::Button::new("Move step up"))
                                    .clicked()
                                {
                                    move_step = Some((index, index - 1));
                                }
                                if ui
                                    .add_enabled(
                                        index + 1 < count,
                                        egui::Button::new("Move step down"),
                                    )
                                    .clicked()
                                {
                                    move_step = Some((index, index + 1));
                                }
                                if ui.button("Remove step").clicked() {
                                    remove = Some(index);
                                }
                            });
                        });
                    });
                }
                if let Some(index) = remove {
                    self.steps.remove(index);
                } else if let Some((a, b)) = move_step {
                    self.steps.swap(a, b);
                }
                if ui
                    .add_enabled(self.steps.len() < 128, egui::Button::new("Add step"))
                    .clicked()
                {
                    self.steps.push(Step {
                        id: unique("step", self.steps.iter().map(|s| s.id.as_str())),
                        kind: "press".into(),
                        target: self.targets.keys().next().cloned().unwrap_or_default(),
                        effect: "read".into(),
                        ..Default::default()
                    });
                }
            });
        before != self.source()
    }
}

fn unique<'a>(prefix: &str, names: impl Iterator<Item = &'a str>) -> String {
    let existing: Vec<_> = names.collect();
    for suffix in 1..=129 {
        let name = format!("{prefix}_{suffix}");
        if !existing.contains(&name.as_str()) {
            return name;
        }
    }
    unreachable!("editor enforces 128 item limit")
}

fn field(ui: &mut egui::Ui, label: &str, value: &mut String, limit: usize) -> bool {
    editable_text(ui, label, label, value, limit, false).changed()
}

fn number(ui: &mut egui::Ui, label: &str, value: &mut u32, range: std::ops::RangeInclusive<u32>) {
    ui.horizontal(|ui| {
        let label = ui.label(label);
        ui.add(egui::DragValue::new(value).range(range))
            .labelled_by(label.id);
    });
}

pub fn rect_ui(ui: &mut egui::Ui, label: &str, rect: &mut PixelRect, width: u32, height: u32) {
    ui.push_id(label, |ui| {
        ui.label(label);
        number(ui, "X", &mut rect.x, 0..=width.saturating_sub(1));
        number(ui, "Y", &mut rect.y, 0..=height.saturating_sub(1));
        number(ui, "Width", &mut rect.width, 1..=width.max(1));
        number(ui, "Height", &mut rect.height, 1..=height.max(1));
    });
}

fn choice(ui: &mut egui::Ui, label: &str, value: &mut String, options: &[&str]) {
    egui::ComboBox::from_label(label)
        .selected_text(value.as_str())
        .show_ui(ui, |ui| {
            for option in options {
                ui.selectable_value(value, (*option).into(), *option);
            }
        });
}

fn semantic_selector_ui(
    ui: &mut egui::Ui,
    role: &mut String,
    name: &mut String,
    identifier: &mut String,
    ancestor: &mut String,
) {
    field(ui, "Role", role, 512);
    field(ui, "Exact accessible name", name, 512);
    field(ui, "Stable identifier", identifier, 512);
    field(ui, "Ancestor name", ancestor, 512);
}

fn predicate_ui(ui: &mut egui::Ui, label: &str, predicate: &mut Option<Predicate>) {
    let predicate = predicate.get_or_insert_with(|| Predicate {
        op: "exists".into(),
        ..Default::default()
    });
    choice(
        ui,
        label,
        &mut predicate.op,
        &["exists", "equals", "not_equals", "contains"],
    );
    if predicate.op != "exists" {
        reference_ui(
            ui,
            "Expected",
            predicate.expected.get_or_insert_with(|| Reference {
                source: "literal".into(),
                ..Default::default()
            }),
        );
    }
}

fn reference_ui(ui: &mut egui::Ui, label: &str, value: &mut Reference) {
    ui.push_id(label, |ui| {
        ui.label(label);
        let previous = value.source.clone();
        choice(
            ui,
            "Reference source",
            &mut value.source,
            &["input", "output", "literal"],
        );
        if previous != value.source {
            value.key.clear();
            value.literal = None;
        }
        if value.source != "literal" {
            field(ui, "Reference key", &mut value.key, 96);
        } else {
            let literal = value.literal.get_or_insert_with(|| TypedValue {
                kind: "string".into(),
                ..Default::default()
            });
            let previous = literal.kind.clone();
            choice(
                ui,
                "Literal type",
                &mut literal.kind,
                &["string", "integer", "money", "boolean"],
            );
            if previous != literal.kind {
                *literal = TypedValue {
                    kind: literal.kind.clone(),
                    ..Default::default()
                };
            }
            match literal.kind.as_str() {
                "boolean" => {
                    ui.checkbox(&mut literal.boolean, "Literal value");
                }
                "integer" | "money" => {
                    ui.horizontal(|ui| {
                        let label = ui.label("Literal integer (money uses minor units)");
                        ui.add(egui::DragValue::new(&mut literal.integer))
                            .labelled_by(label.id);
                    });
                    if literal.kind == "money" {
                        field(ui, "Literal currency", &mut literal.currency, 3);
                    }
                }
                _ => {
                    field(ui, "Literal text", &mut literal.text, 65536);
                }
            }
        }
    });
}

#[cfg(test)]
mod tests {
    use super::Document;
    use eframe::egui;
    use egui_kittest::{
        Harness,
        kittest::{NodeT, Queryable},
    };
    use serde_json::{Value, json};

    fn document_harness(doc: Document) -> Harness<'static, Document> {
        Harness::builder()
            .with_size(egui::vec2(1280.0, 2000.0))
            .build_ui_state(
                |ui, doc| {
                    egui::ScrollArea::vertical().show(ui, |ui| {
                        doc.ui(ui, &mut None);
                    });
                },
                doc,
            )
    }

    fn set_text_value(harness: &mut Harness<'static, Document>, label: &str, value: &str) {
        let (target_node, target_tree) = harness
            .get_by_role_and_label(egui::accesskit::Role::TextInput, label)
            .accesskit_node()
            .locate();
        harness.event(egui::Event::AccessKitActionRequest(
            egui::accesskit::ActionRequest {
                action: egui::accesskit::Action::SetValue,
                target_node,
                target_tree,
                data: Some(egui::accesskit::ActionData::Value(value.into())),
            },
        ));
        harness.run_steps(2);
    }

    fn minimal_doc(targets: Value, recoveries: Value, steps: Value) -> Document {
        let source = json!({
            "schema_version": 1,
            "id": "test.doc",
            "revision": "1",
            "application": "jarvis-bank",
            "targets": targets,
            "recoveries": recoveries,
            "steps": steps,
            "limits": {
                "max_actions": 10,
                "active_seconds": 60,
                "observation_attempts": 2,
                "intervention_seconds": 60
            }
        });
        Document::from_compiled_source(&source.to_string()).unwrap()
    }

    #[test]
    fn canonical_fields_survive_structured_round_trip() {
        for source in [
            include_str!("../../../../examples/balance.json"),
            include_str!("../../../../examples/create-subaccount.json"),
        ] {
            let before: serde_json::Value = serde_json::from_str(source).unwrap();
            let after: serde_json::Value = serde_json::from_str(
                &Document::from_compiled_source(source)
                    .unwrap()
                    .source()
                    .unwrap(),
            )
            .unwrap();
            assert_eq!(
                before, after,
                "forms must not erase fields that are not currently visible"
            );
        }
    }

    #[test]
    fn unsupported_fields_are_refused_instead_of_silently_erased() {
        let source = include_str!("../../../../examples/balance.json")
            .replace("\"limits\":", "\"new_semantics\":true,\"limits\":");
        assert!(
            Document::from_compiled_source(&source)
                .err()
                .unwrap()
                .contains("unknown field")
        );
    }

    #[test]
    fn insert_semantic_target_populates_strategy_and_enforces_limits() {
        let mut doc =
            Document::from_compiled_source(include_str!("../../../../examples/balance.json"))
                .unwrap();
        doc.insert_semantic_target(
            "submit_btn",
            "button",
            "Submit",
            "btn-submit",
            "Lookup Form",
        )
        .unwrap();
        let value: serde_json::Value = serde_json::from_str(&doc.source().unwrap()).unwrap();
        let target = &value["targets"]["submit_btn"];
        assert_eq!(target["stability"], "identifier");
        assert_eq!(target["strategies"][0]["role"], "button");
        assert_eq!(target["strategies"][0]["name"], "Submit");
        assert_eq!(target["strategies"][0]["identifier"], "btn-submit");
        assert_eq!(target["strategies"][0]["ancestor"], "Lookup Form");

        // Duplicate key is rejected.
        assert!(
            doc.insert_semantic_target("submit_btn", "button", "Submit", "", "")
                .is_err()
        );
        // Empty semantic attributes are rejected.
        assert!(
            doc.insert_semantic_target("empty_attr", "", "", "", "")
                .is_err()
        );
    }

    #[test]
    fn strategy_rung_semantic_selector_fields_edit_via_accesskit() {
        let doc = minimal_doc(
            json!({
                "search": {
                    "strategies": [{
                        "role": "button",
                        "name": "Search"
                    }]
                }
            }),
            json!([]),
            json!([]),
        );
        let mut harness = document_harness(doc);
        harness.run_steps(2);
        harness.get_by_label("Targets").click();
        harness.run_steps(2);

        set_text_value(&mut harness, "Role", "link");
        set_text_value(&mut harness, "Exact accessible name", "Find member");
        set_text_value(&mut harness, "Stable identifier", "btn_search");
        set_text_value(&mut harness, "Ancestor name", "Toolbar");

        let edited: Value = serde_json::from_str(&harness.state().source().unwrap()).unwrap();
        let rung = &edited["targets"]["search"]["strategies"][0];
        assert_eq!(rung["role"], "link");
        assert_eq!(rung["name"], "Find member");
        assert_eq!(rung["identifier"], "btn_search");
        assert_eq!(rung["ancestor"], "Toolbar");
        assert!(edited["targets"]["search"].get("role").is_none());
    }

    #[test]
    fn flat_target_semantic_selector_fields_edit_via_accesskit() {
        let doc = minimal_doc(
            json!({
                "status": {
                    "role": "text_field",
                    "name": "Status"
                }
            }),
            json!([]),
            json!([]),
        );
        let mut harness = document_harness(doc);
        harness.run_steps(2);
        harness.get_by_label("Targets").click();
        harness.run_steps(2);

        set_text_value(&mut harness, "Role", "label");
        set_text_value(&mut harness, "Exact accessible name", "Banner status");
        set_text_value(&mut harness, "Stable identifier", "status_banner");
        set_text_value(&mut harness, "Ancestor name", "Main form");

        let edited: Value = serde_json::from_str(&harness.state().source().unwrap()).unwrap();
        let target = &edited["targets"]["status"];
        assert_eq!(target["role"], "label");
        assert_eq!(target["name"], "Banner status");
        assert_eq!(target["identifier"], "status_banner");
        assert_eq!(target["ancestor"], "Main form");
        assert!(target.get("strategies").is_none());
    }

    #[test]
    fn recovery_predicate_initializes_edits_expected_and_preserves_it_on_exists() {
        let doc = minimal_doc(
            json!({
                "banner": { "role": "label", "name": "Banner" },
                "dismiss": { "role": "button", "name": "Dismiss" }
            }),
            json!([
                {
                    "id": "dismiss_banner",
                    "when": { "target": "banner" },
                    "action": { "kind": "press", "target": "dismiss" },
                    "max": 1
                }
            ]),
            json!([]),
        );
        let mut harness = document_harness(doc);
        harness.run_steps(2);
        harness.get_by_label("Recoveries").click();
        harness.run_steps(2);

        // None predicate is initialized to "exists" and Expected reference is hidden.
        let initialized: Value = serde_json::from_str(&harness.state().source().unwrap()).unwrap();
        assert_eq!(
            initialized["recoveries"][0]["when"]["predicate"]["op"],
            "exists"
        );
        assert!(harness.query_by_label("When predicate").is_some());
        assert!(harness.query_by_label("Literal text").is_none());

        // Switching to a non-exists op renders Expected and allows editing its literal text.
        harness.state_mut().recoveries[0]
            .when
            .predicate
            .as_mut()
            .unwrap()
            .op = "contains".into();
        harness.run_steps(2);
        set_text_value(&mut harness, "Literal text", "Session expired");

        let with_expected: Value =
            serde_json::from_str(&harness.state().source().unwrap()).unwrap();
        assert_eq!(
            with_expected["recoveries"][0]["when"]["predicate"]["expected"]["literal"]["text"],
            "Session expired"
        );

        // Switching back to "exists" hides Expected without erasing predicate.expected.
        harness.state_mut().recoveries[0]
            .when
            .predicate
            .as_mut()
            .unwrap()
            .op = "exists".into();
        harness.run_steps(2);
        assert!(harness.query_by_label("Literal text").is_none());
        let preserved: Value = serde_json::from_str(&harness.state().source().unwrap()).unwrap();
        assert_eq!(
            preserved["recoveries"][0]["when"]["predicate"]["op"],
            "exists"
        );
        assert_eq!(
            preserved["recoveries"][0]["when"]["predicate"]["expected"]["literal"]["text"],
            "Session expired"
        );
    }

    #[test]
    fn rename_target_propagates_across_steps_and_recoveries() {
        let mut doc =
            Document::from_compiled_source(include_str!("../../../../examples/balance.json"))
                .unwrap();
        // In balance.json: "search" is referenced in steps[1].target and recoveries[0].when.target;
        // "dismiss" is referenced in recoveries[0].action.target.
        doc.rename_target("search", "lookup_btn").unwrap();
        doc.rename_target("dismiss", "close_overlay").unwrap();

        let value: serde_json::Value = serde_json::from_str(&doc.source().unwrap()).unwrap();
        assert!(value["targets"].get("search").is_none());
        assert!(value["targets"].get("lookup_btn").is_some());
        assert!(value["targets"].get("dismiss").is_none());
        assert!(value["targets"].get("close_overlay").is_some());
        assert_eq!(value["steps"][1]["target"], "lookup_btn");
        assert_eq!(value["recoveries"][0]["when"]["target"], "lookup_btn");
        assert_eq!(value["recoveries"][0]["action"]["target"], "close_overlay");

        // Duplicate or empty rename is rejected without losing existing target.
        assert!(doc.rename_target("lookup_btn", "balance").is_err());
        assert!(doc.rename_target("lookup_btn", "").is_err());
        assert!(doc.targets.contains_key("lookup_btn"));
    }

    #[test]
    fn step_predicate_renders_for_assert_wait_branch_and_not_press() {
        for kind in ["assert", "wait", "branch"] {
            let doc = minimal_doc(
                json!({
                    "status": { "role": "text_field", "name": "Status" }
                }),
                json!([]),
                json!([
                    {
                        "id": "check",
                        "kind": kind,
                        "target": "status",
                        "effect": "read"
                    }
                ]),
            );
            let mut harness = document_harness(doc);
            harness.run_steps(2);
            harness.get_by_label(&format!("1. check · {kind}")).click();
            harness.run_steps(2);

            let initialized: Value =
                serde_json::from_str(&harness.state().source().unwrap()).unwrap();
            assert_eq!(initialized["steps"][0]["predicate"]["op"], "exists");
            assert!(harness.query_by_label("Predicate").is_some());
            assert!(harness.query_by_label("Literal text").is_none());

            harness.state_mut().steps[0].predicate.as_mut().unwrap().op = "equals".into();
            harness.run_steps(2);
            set_text_value(&mut harness, "Literal text", "Ready");

            let edited: Value = serde_json::from_str(&harness.state().source().unwrap()).unwrap();
            assert_eq!(
                edited["steps"][0]["predicate"]["expected"]["literal"]["text"],
                "Ready"
            );
        }

        // Non-predicate step kind must not render "Predicate" or populate step.predicate.
        let doc = minimal_doc(
            json!({
                "search": { "role": "button", "name": "Search" }
            }),
            json!([]),
            json!([
                {
                    "id": "press_search",
                    "kind": "press",
                    "target": "search",
                    "effect": "read"
                }
            ]),
        );
        let mut harness = document_harness(doc);
        harness.run_steps(2);
        harness.get_by_label("1. press_search · press").click();
        harness.run_steps(2);
        assert!(harness.query_by_label("Predicate").is_none());
        let serialized: Value = serde_json::from_str(&harness.state().source().unwrap()).unwrap();
        assert!(serialized["steps"][0].get("predicate").is_none());
    }
}
