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
        #[cfg(test)]
        SOURCE_SERIALIZATION_COUNT.with(|count| count.set(count.get() + 1));
        let source = serde_json::to_string_pretty(self).map_err(|e| e.to_string())?;
        if source.len() > 1024 * 1024 {
            return Err("Edited document exceeds 1 MiB.".into());
        }
        Ok(source)
    }

    pub fn ui(&mut self, ui: &mut egui::Ui, open_anchor_studio: &mut Option<String>) -> bool {
        let mut changed = false;
        ui.heading("Structured capability editor");
        ui.label("Edit the artifact using forms. Compile to validate types, targets, edges and policy before registration or execution.");
        egui::CollapsingHeader::new("Identity and limits")
            .default_open(true)
            .show(ui, |ui| {
                changed |= field(ui, "Capability ID", &mut self.id, 96);
                changed |= field(ui, "Revision", &mut self.revision, 512);
                changed |= field(ui, "Application", &mut self.application, 512);
                changed |= field(ui, "Description", &mut self.description, 4096);
                changed |= number(
                    ui,
                    "Maximum actions",
                    &mut self.limits.max_actions,
                    1..=1000,
                );
                changed |= number(
                    ui,
                    "Active seconds",
                    &mut self.limits.active_seconds,
                    1..=3600,
                );
                changed |= number(
                    ui,
                    "Observation attempts",
                    &mut self.limits.observation_attempts,
                    1..=5,
                );
                changed |= number(
                    ui,
                    "Intervention seconds",
                    &mut self.limits.intervention_seconds,
                    1..=3600,
                );
            });
        egui::CollapsingHeader::new("Parameters").show(ui, |ui| {
            let mut remove = None;
            if let Some(parameters) = self.parameters.as_mut() {
                for (index, parameter) in parameters.iter_mut().enumerate() {
                    ui.push_id(index, |ui| {
                        ui.group(|ui| {
                            changed |= field(ui, "Parameter name", &mut parameter.name, 96);
                            changed |= choice(
                                ui,
                                "Parameter type",
                                &mut parameter.kind,
                                &["string", "integer", "money", "boolean"],
                            );
                            changed |= ui
                                .checkbox(&mut parameter.sensitive, "Sensitive parameter")
                                .changed();
                            if ui.button("Remove parameter").clicked() {
                                remove = Some(index);
                            }
                        });
                    });
                }
                if let Some(index) = remove {
                    parameters.remove(index);
                    changed = true;
                }
            }
            let parameter_count = self.parameters.as_ref().map_or(0, Vec::len);
            if ui
                .add_enabled(parameter_count < 128, egui::Button::new("Add parameter"))
                .clicked()
            {
                let parameters = self.parameters.get_or_insert_with(Vec::new);
                let name = unique("parameter", parameters.iter().map(|p| p.name.as_str()));
                parameters.push(Parameter {
                    name,
                    kind: "string".into(),
                    sensitive: true,
                });
                changed = true;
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
                            changed |= rect_ui(ui, "Search region", &mut visual.search, visual.frame_width, visual.frame_height);
                            changed |= number(ui, "Click X inside template", &mut visual.click.x, 0..=visual.width.saturating_sub(1));
                            changed |= number(ui, "Click Y inside template", &mut visual.click.y, 0..=visual.height.saturating_sub(1));
                            ui.label("Only click steps with business effect change can use this target. Text extraction requires an accessibility target.");
                        } else {
                            changed |= field(ui, "Rationale", &mut target.rationale, 512);
                            changed |= choice(ui, "Stability", &mut target.stability, &["", "semantic", "identifier", "visual"]);
                            if target.stability.is_empty() {
                                target.stability.clear();
                            }
                            let mut remove_strategy = None;
                            for (index, strategy) in target.strategies.iter_mut().enumerate() {
                                ui.push_id(index, |ui| {
                                    ui.group(|ui| {
                                        ui.label(format!("Strategy {}", index + 1));
                                        changed |= semantic_selector_ui(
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
                                changed = true;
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
                                changed = true;
                            }
                            if target.strategies.is_empty() {
                                ui.label("Flat selector (no ladder)");
                                changed |= semantic_selector_ui(
                                    ui,
                                    &mut target.role,
                                    &mut target.name,
                                    &mut target.identifier,
                                    &mut target.ancestor,
                                );
                            } else if !target.role.is_empty()
                                || !target.name.is_empty()
                                || !target.identifier.is_empty()
                                || !target.ancestor.is_empty()
                            {
                                target.role.clear();
                                target.name.clear();
                                target.identifier.clear();
                                target.ancestor.clear();
                                changed = true;
                            }
                        }
                        if ui.button("Remove target").clicked() { remove = Some(key.clone()); }
                    });
                });
            }
            if let Some(key) = remove
                && self.targets.remove(&key).is_some()
            {
                changed = true;
            }
            if let Some((old, new)) = rename {
                match self.rename_target(&old, &new) {
                    Ok(()) => changed = true,
                    Err(error) => {
                        ui.colored_label(egui::Color32::RED, error);
                    }
                }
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
                changed = true;
            }
        });
        egui::CollapsingHeader::new("Outputs contract").show(ui, |ui| {
            let mut remove = None;
            for (index, output) in self.outputs.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        changed |= field(ui, "Output name", &mut output.name, 96);
                        changed |= choice(
                            ui,
                            "Output type",
                            &mut output.kind,
                            &["string", "integer", "money", "boolean"],
                        );
                        if output.kind == "money" {
                            changed |= field(ui, "Currency", &mut output.currency, 3);
                        } else if !output.currency.is_empty() {
                            output.currency.clear();
                            changed = true;
                        }
                        changed |= field(ui, "Description", &mut output.description, 512);
                        if ui.button("Remove output").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                self.outputs.remove(index);
                changed = true;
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
                changed = true;
            }
        });
        egui::CollapsingHeader::new("Outcomes").show(ui, |ui| {
            let mut remove = None;
            for (index, outcome) in self.outcomes.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        changed |= field(ui, "Outcome ID", &mut outcome.id, 96);
                        changed |= choice(
                            ui,
                            "Outcome kind",
                            &mut outcome.kind,
                            &["success", "business"],
                        );
                        changed |= field(ui, "Description", &mut outcome.description, 512);
                        let joined = outcome.outputs.join(",");
                        let mut draft = joined.clone();
                        if field(ui, "Output names (comma-separated)", &mut draft, 512)
                            && draft != joined
                        {
                            let next_outputs: Vec<String> = draft
                                .split(',')
                                .map(str::trim)
                                .filter(|s| !s.is_empty())
                                .map(str::to_string)
                                .collect();
                            if next_outputs != outcome.outputs {
                                outcome.outputs = next_outputs;
                                changed = true;
                            }
                        }
                        if ui.button("Remove outcome").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                self.outcomes.remove(index);
                changed = true;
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
                changed = true;
            }
        });
        egui::CollapsingHeader::new("Recoveries").show(ui, |ui| {
            let targets: Vec<_> = self.targets.keys().map(String::as_str).collect();
            let mut remove = None;
            for (index, recovery) in self.recoveries.iter_mut().enumerate() {
                ui.push_id(index, |ui| {
                    ui.group(|ui| {
                        changed |= field(ui, "Recovery ID", &mut recovery.id, 96);
                        changed |= choice(ui, "When target", &mut recovery.when.target, &targets);
                        changed |= predicate_ui(ui, "When predicate", &mut recovery.when.predicate);
                        changed |= choice(ui, "Action kind", &mut recovery.action.kind, &["press"]);
                        changed |=
                            choice(ui, "Action target", &mut recovery.action.target, &targets);
                        changed |= number(ui, "Max applications", &mut recovery.max, 1..=8);
                        if ui.button("Remove recovery").clicked() {
                            remove = Some(index);
                        }
                    });
                });
            }
            if let Some(index) = remove {
                self.recoveries.remove(index);
                changed = true;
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
                changed = true;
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
                            changed |= field(ui, "Step ID", &mut step.id, 96);
                            let previous_kind = step.kind.clone();
                            changed |= choice(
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
                                changed = true;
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
                                    changed |= field(ui, "Outcome", &mut step.outcome, 96);
                                } else {
                                    changed |= choice(ui, "Outcome", &mut step.outcome, &outcomes);
                                }
                            } else {
                                changed |= choice(ui, "Target", &mut step.target, &targets);
                                changed |= choice(
                                    ui,
                                    "Business effect",
                                    &mut step.effect,
                                    &["read", "change"],
                                );
                            }
                            if matches!(step.kind.as_str(), "set_value" | "type_text" | "scroll") {
                                let input = step.input.get_or_insert_with(|| {
                                    changed = true;
                                    Reference {
                                        source: "input".into(),
                                        ..Default::default()
                                    }
                                });
                                changed |= reference_ui(ui, "Input", input);
                            }
                            if matches!(step.kind.as_str(), "assert" | "wait" | "branch") {
                                changed |= predicate_ui(ui, "Predicate", &mut step.predicate);
                            }
                            if step.kind == "extract" {
                                changed |= field(ui, "Output name", &mut step.output, 96);
                                let previous_type = step.output_type.clone();
                                changed |= choice(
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
                                    changed |= field(ui, "Output currency", &mut step.currency, 3);
                                }
                            }
                            changed |=
                                field(ui, "Next step (empty = sequential)", &mut step.next, 96);
                            if step.kind == "branch" {
                                changed |= field(ui, "Otherwise step", &mut step.otherwise, 96);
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
                    changed = true;
                } else if let Some((a, b)) = move_step {
                    self.steps.swap(a, b);
                    changed = true;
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
                    changed = true;
                }
            });
        changed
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

fn number(
    ui: &mut egui::Ui,
    label: &str,
    value: &mut u32,
    range: std::ops::RangeInclusive<u32>,
) -> bool {
    ui.horizontal(|ui| {
        let label = ui.label(label);
        ui.add(egui::DragValue::new(value).range(range))
            .labelled_by(label.id)
            .changed()
    })
    .inner
}

pub fn rect_ui(
    ui: &mut egui::Ui,
    label: &str,
    rect: &mut PixelRect,
    width: u32,
    height: u32,
) -> bool {
    ui.push_id(label, |ui| {
        ui.label(label);
        let mut changed = false;
        changed |= number(ui, "X", &mut rect.x, 0..=width.saturating_sub(1));
        changed |= number(ui, "Y", &mut rect.y, 0..=height.saturating_sub(1));
        changed |= number(ui, "Width", &mut rect.width, 1..=width.max(1));
        changed |= number(ui, "Height", &mut rect.height, 1..=height.max(1));
        changed
    })
    .inner
}

fn choice(ui: &mut egui::Ui, label: &str, value: &mut String, options: &[&str]) -> bool {
    let mut changed = false;
    egui::ComboBox::from_label(label)
        .selected_text(value.as_str())
        .show_ui(ui, |ui| {
            for option in options {
                changed |= ui
                    .selectable_value(value, (*option).into(), *option)
                    .changed();
            }
        });
    changed
}

fn semantic_selector_ui(
    ui: &mut egui::Ui,
    role: &mut String,
    name: &mut String,
    identifier: &mut String,
    ancestor: &mut String,
) -> bool {
    let mut changed = false;
    changed |= field(ui, "Role", role, 512);
    changed |= field(ui, "Exact accessible name", name, 512);
    changed |= field(ui, "Stable identifier", identifier, 512);
    changed |= field(ui, "Ancestor name", ancestor, 512);
    changed
}

fn predicate_ui(ui: &mut egui::Ui, label: &str, predicate: &mut Option<Predicate>) -> bool {
    let mut changed = false;
    let predicate = predicate.get_or_insert_with(|| {
        changed = true;
        Predicate {
            op: "exists".into(),
            ..Default::default()
        }
    });
    changed |= choice(
        ui,
        label,
        &mut predicate.op,
        &["exists", "equals", "not_equals", "contains"],
    );
    if predicate.op != "exists" {
        let expected = predicate.expected.get_or_insert_with(|| {
            changed = true;
            Reference {
                source: "literal".into(),
                ..Default::default()
            }
        });
        changed |= reference_ui(ui, "Expected", expected);
    }
    changed
}

fn reference_ui(ui: &mut egui::Ui, label: &str, value: &mut Reference) -> bool {
    ui.push_id(label, |ui| {
        let mut changed = false;
        ui.label(label);
        let previous = value.source.clone();
        changed |= choice(
            ui,
            "Reference source",
            &mut value.source,
            &["input", "output", "literal"],
        );
        if previous != value.source {
            value.key.clear();
            value.literal = None;
            changed = true;
        }
        if value.source != "literal" {
            changed |= field(ui, "Reference key", &mut value.key, 96);
        } else {
            let literal = value.literal.get_or_insert_with(|| {
                changed = true;
                TypedValue {
                    kind: "string".into(),
                    ..Default::default()
                }
            });
            let previous = literal.kind.clone();
            changed |= choice(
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
                changed = true;
            }
            match literal.kind.as_str() {
                "boolean" => {
                    changed |= ui.checkbox(&mut literal.boolean, "Literal value").changed();
                }
                "integer" | "money" => {
                    changed |= ui
                        .horizontal(|ui| {
                            let label = ui.label("Literal integer (money uses minor units)");
                            ui.add(egui::DragValue::new(&mut literal.integer))
                                .labelled_by(label.id)
                                .changed()
                        })
                        .inner;
                    if literal.kind == "money" {
                        changed |= field(ui, "Literal currency", &mut literal.currency, 3);
                    }
                }
                _ => {
                    changed |= field(ui, "Literal text", &mut literal.text, 65536);
                }
            }
        }
        changed
    })
    .inner
}

#[cfg(test)]
thread_local! {
    static SOURCE_SERIALIZATION_COUNT: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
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

    struct TrackedDoc {
        doc: Document,
        open_anchor_studio: Option<String>,
        changed_frames: usize,
        last_changed: bool,
    }

    fn reset_source_calls() {
        super::SOURCE_SERIALIZATION_COUNT.with(|count| count.set(0));
    }

    fn source_calls() -> usize {
        super::SOURCE_SERIALIZATION_COUNT.with(std::cell::Cell::get)
    }

    fn tracked_harness(doc: Document) -> Harness<'static, TrackedDoc> {
        Harness::builder()
            .with_size(egui::vec2(1280.0, 2400.0))
            .build_ui_state(
                |ui, state| {
                    // Combo popups scroll past `combo_height` (200 px by default). Options such as
                    // "branch" and "conclude" in the 10-entry "Step kind" list then sit outside the
                    // popup's clip rect, so a pointer click on them dismisses the popup without
                    // selecting. Keep the whole list visible so the helper clicks what it targets.
                    ui.spacing_mut().combo_height = 600.0;
                    egui::ScrollArea::vertical().show(ui, |ui| {
                        let changed = state.doc.ui(ui, &mut state.open_anchor_studio);
                        state.last_changed = changed;
                        if changed {
                            state.changed_frames += 1;
                        }
                    });
                },
                TrackedDoc {
                    doc,
                    open_anchor_studio: None,
                    changed_frames: 0,
                    last_changed: false,
                },
            )
    }

    fn reset_changed(harness: &mut Harness<'static, TrackedDoc>) {
        harness.state_mut().changed_frames = 0;
        harness.state_mut().last_changed = false;
    }

    fn take_changed(harness: &mut Harness<'static, TrackedDoc>) -> bool {
        let changed = harness.state().changed_frames > 0;
        reset_changed(harness);
        changed
    }

    fn set_tracked_text(harness: &mut Harness<'static, TrackedDoc>, label: &str, value: &str) {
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

    fn select_combo_option(harness: &mut Harness<'static, TrackedDoc>, label: &str, option: &str) {
        harness
            .get_by_role_and_label(egui::accesskit::Role::ComboBox, label)
            .click();
        harness.run_steps(2);
        harness.get_by_label(option).click();
        harness.run_steps(2);
    }

    fn set_drag_value(harness: &mut Harness<'static, TrackedDoc>, label: &str, value: &str) {
        harness.get_by_label(label).click();
        harness.run_steps(1);
        harness.event(egui::Event::Text(value.into()));
        harness.key_press(egui::Key::Enter);
        harness.run_steps(2);
    }

    fn visual_anchor_json(payload_len: usize) -> Value {
        json!({
            "png_base64": "A".repeat(payload_len),
            "sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
            "width": 64,
            "height": 32,
            "frame_width": 1280,
            "frame_height": 720,
            "window_width": 1280.0,
            "window_height": 720.0,
            "scale": 1.0,
            "search": { "x": 10, "y": 20, "width": 200, "height": 100 },
            "click": { "x": 12, "y": 14 }
        })
    }

    #[test]
    fn ui_returns_false_on_idle_header_toggles_rename_draft_and_anchor_studio() {
        let doc = minimal_doc(
            json!({
                "search": {
                    "strategies": [{ "role": "button", "name": "Search" }],
                    "rationale": "Primary search button",
                    "stability": "semantic"
                },
                "anchor": {
                    "visual": visual_anchor_json(64)
                }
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
        let mut harness = tracked_harness(doc);
        reset_source_calls();
        harness.run_steps(3);
        assert!(!take_changed(&mut harness), "idle frames must return false");
        assert_eq!(
            source_calls(),
            0,
            "unmodified frames must not serialize the document"
        );

        // Toggle all section headers and a step header.
        for header in [
            "Parameters",
            "Targets",
            "Outputs contract",
            "Outcomes",
            "Recoveries",
            "1. press_search · press",
        ] {
            harness.get_by_label(header).click();
            harness.run_steps(2);
            assert!(
                !take_changed(&mut harness),
                "toggling header `{header}` must return false"
            );
        }
        assert!(
            harness.state().doc.parameters.is_none(),
            "opening Parameters when None must keep parameters as None"
        );

        // Typing in Target key rename draft must return false.
        let target_key_nodes: Vec<_> = harness
            .get_all_by_role_and_label(egui::accesskit::Role::TextInput, "Target key")
            .collect();
        let (target_node, target_tree) = target_key_nodes[0].accesskit_node().locate();
        harness.event(egui::Event::AccessKitActionRequest(
            egui::accesskit::ActionRequest {
                action: egui::accesskit::Action::SetValue,
                target_node,
                target_tree,
                data: Some(egui::accesskit::ActionData::Value("search".into())),
            },
        ));
        harness.run_steps(2);
        assert!(
            !take_changed(&mut harness),
            "typing into target rename draft must return false"
        );

        // Applying an invalid (duplicate) rename must return false.
        harness
            .get_by_label("Apply target rename and update step/recovery references")
            .click();
        harness.run_steps(2);
        assert!(
            !take_changed(&mut harness),
            "failed rename_target must return false"
        );

        // Clicking Open in Anchor Studio only sets the callback target and must return false.
        harness.get_by_label("Open in Anchor Studio").click();
        harness.run_steps(2);
        assert_eq!(
            harness.state().open_anchor_studio.as_deref(),
            Some("anchor")
        );
        assert!(
            !take_changed(&mut harness),
            "Open in Anchor Studio must return false"
        );
        assert_eq!(
            source_calls(),
            0,
            "idle/non-mutating interactions must never call Document::source"
        );
    }

    #[test]
    fn ui_returns_true_for_identity_limits_parameters_and_outputs() {
        let doc = minimal_doc(json!({}), json!([]), json!([]));
        let mut harness = tracked_harness(doc);
        harness.run_steps(2);
        reset_changed(&mut harness);

        // Identity text fields.
        for (label, value) in [
            ("Capability ID", "cap.updated"),
            ("Revision", "2"),
            ("Application", "bank-next"),
            ("Description", "Updated description"),
        ] {
            set_tracked_text(&mut harness, label, value);
            assert!(
                take_changed(&mut harness),
                "editing `{label}` must return true"
            );
        }

        // Limits DragValues.
        for (label, value) in [
            ("Maximum actions", "25"),
            ("Active seconds", "120"),
            ("Observation attempts", "4"),
            ("Intervention seconds", "90"),
        ] {
            set_drag_value(&mut harness, label, value);
            assert!(
                take_changed(&mut harness),
                "editing `{label}` must return true"
            );
        }
        assert_eq!(harness.state().doc.limits.max_actions, 25);
        assert_eq!(harness.state().doc.limits.active_seconds, 120);
        assert_eq!(harness.state().doc.limits.observation_attempts, 4);
        assert_eq!(harness.state().doc.limits.intervention_seconds, 90);

        // Parameters: open (no change), add, edit name/type/sensitive, remove.
        harness.get_by_label("Parameters").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));
        assert!(harness.state().doc.parameters.is_none());

        harness.get_by_label("Add parameter").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Add parameter must return true");
        assert_eq!(harness.state().doc.parameters.as_ref().unwrap().len(), 1);

        set_tracked_text(&mut harness, "Parameter name", "account_id");
        assert!(
            take_changed(&mut harness),
            "Parameter name edit must return true"
        );

        select_combo_option(&mut harness, "Parameter type", "integer");
        assert!(
            take_changed(&mut harness),
            "Parameter type choice must return true"
        );

        harness
            .get_by_role_and_label(egui::accesskit::Role::CheckBox, "Sensitive parameter")
            .click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Sensitive checkbox must return true"
        );

        harness.get_by_label("Remove parameter").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Remove parameter must return true"
        );
        assert!(harness.state().doc.parameters.as_ref().unwrap().is_empty());

        // Outputs contract: add, edit name, switch to money, set currency, switch back, edit description, remove.
        harness.get_by_label("Outputs contract").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        harness.get_by_label("Add output").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Add output must return true");

        set_tracked_text(&mut harness, "Output name", "total_balance");
        assert!(
            take_changed(&mut harness),
            "Output name edit must return true"
        );

        select_combo_option(&mut harness, "Output type", "money");
        assert!(
            take_changed(&mut harness),
            "Output type choice must return true"
        );

        set_tracked_text(&mut harness, "Currency", "USD");
        assert!(
            take_changed(&mut harness),
            "Output currency edit must return true"
        );

        select_combo_option(&mut harness, "Output type", "string");
        assert!(
            take_changed(&mut harness),
            "Output type switch from money must return true"
        );
        assert!(harness.state().doc.outputs[0].currency.is_empty());

        // Inject a stale non-empty currency on a non-money output; next frame must clear it and return true.
        harness.state_mut().doc.outputs[0].currency = "EUR".into();
        harness.run_steps(1);
        assert!(
            take_changed(&mut harness),
            "clearing stale non-empty output currency must return true"
        );
        assert!(harness.state().doc.outputs[0].currency.is_empty());
        harness.run_steps(2);
        assert!(
            !take_changed(&mut harness),
            "already-empty output currency clear must be a no-op"
        );

        let desc_nodes: Vec<_> = harness
            .get_all_by_role_and_label(egui::accesskit::Role::TextInput, "Description")
            .collect();
        let (target_node, target_tree) = desc_nodes.last().unwrap().accesskit_node().locate();
        harness.event(egui::Event::AccessKitActionRequest(
            egui::accesskit::ActionRequest {
                action: egui::accesskit::Action::SetValue,
                target_node,
                target_tree,
                data: Some(egui::accesskit::ActionData::Value("Account total".into())),
            },
        ));
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Output description edit must return true"
        );

        harness.get_by_label("Remove output").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Remove output must return true");
    }

    #[test]
    fn ui_returns_true_for_targets_visual_outcomes_and_recoveries() {
        let doc = minimal_doc(
            json!({
                "stale_target": {
                    "role": "button",
                    "strategies": [{ "role": "button", "name": "Go" }]
                },
                "visual_btn": {
                    "visual": visual_anchor_json(32)
                }
            }),
            json!([]),
            json!([]),
        );
        let mut harness = tracked_harness(doc);
        harness.run_steps(2);
        reset_changed(&mut harness);

        // Opening Targets normalizes stale flat fields on `stale_target` and must return true.
        harness.get_by_label("Targets").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "normalizing non-empty flat fields on a strategy target must return true"
        );
        assert!(harness.state().doc.targets["stale_target"].role.is_empty());

        // Subsequent idle frame must return false.
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        // Visual anchor rect_ui and click coordinates.
        for (label, value) in [
            ("X", "15"),
            ("Y", "25"),
            ("Width", "180"),
            ("Height", "90"),
            ("Click X inside template", "20"),
            ("Click Y inside template", "10"),
        ] {
            set_drag_value(&mut harness, label, value);
            assert!(
                take_changed(&mut harness),
                "editing visual anchor `{label}` must return true"
            );
        }

        // Semantic target fields, stability, strategy add/remove, flat selector, rename, target add/remove.
        set_tracked_text(&mut harness, "Rationale", "Primary go control");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Stability", "identifier");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Role", "link");
        assert!(take_changed(&mut harness));

        harness.get_by_label("Add strategy rung").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Add strategy rung must return true"
        );

        // Remove both strategies so flat selector appears.
        harness
            .get_all_by_label("Remove strategy")
            .next()
            .unwrap()
            .click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Remove strategy must return true"
        );
        harness.get_by_label("Remove strategy").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Exact accessible name", "Flat Go");
        assert!(
            take_changed(&mut harness),
            "flat selector edit must return true"
        );

        // Valid rename of `stale_target` -> `renamed_target`.
        let key_nodes: Vec<_> = harness
            .get_all_by_role_and_label(egui::accesskit::Role::TextInput, "Target key")
            .collect();
        let (target_node, target_tree) = key_nodes[0].accesskit_node().locate();
        harness.event(egui::Event::AccessKitActionRequest(
            egui::accesskit::ActionRequest {
                action: egui::accesskit::Action::SetValue,
                target_node,
                target_tree,
                data: Some(egui::accesskit::ActionData::Value("renamed_target".into())),
            },
        ));
        harness.run_steps(2);
        assert!(
            !take_changed(&mut harness),
            "rename draft typing must return false"
        );

        harness
            .get_by_label("Apply target rename and update step/recovery references")
            .click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "successful rename_target must return true"
        );
        assert!(harness.state().doc.targets.contains_key("renamed_target"));

        harness.get_by_label("Add semantic target").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Add semantic target must return true"
        );

        harness
            .get_all_by_label("Remove target")
            .next()
            .unwrap()
            .click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Remove target must return true");

        // Collapse Targets to keep scroll area compact.
        harness.get_by_label("Targets").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        // Outcomes.
        harness.get_by_label("Outcomes").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        harness.get_by_label("Add outcome").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Add outcome must return true");

        set_tracked_text(&mut harness, "Outcome ID", "done");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Outcome kind", "business");
        assert!(take_changed(&mut harness));

        set_tracked_text(
            &mut harness,
            "Output names (comma-separated)",
            "balance, status",
        );
        assert!(take_changed(&mut harness));
        assert_eq!(
            harness.state().doc.outcomes[0].outputs,
            vec!["balance", "status"]
        );

        harness.get_by_label("Remove outcome").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Remove outcome must return true"
        );

        // Recoveries.
        harness.get_by_label("Recoveries").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        harness.get_by_label("Add recovery").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Add recovery must return true");

        set_tracked_text(&mut harness, "Recovery ID", "close_modal");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "When predicate", "contains");
        assert!(take_changed(&mut harness));

        set_drag_value(&mut harness, "Max applications", "3");
        assert!(take_changed(&mut harness));

        harness.get_by_label("Remove recovery").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Remove recovery must return true"
        );
    }

    #[test]
    fn ui_returns_true_for_steps_references_predicates_and_lazy_inits() {
        let doc = minimal_doc(
            json!({
                "field_a": { "role": "text_field", "name": "Field A" },
                "btn_b": { "role": "button", "name": "Button B" }
            }),
            json!([
                {
                    "id": "rec_lazy",
                    "when": { "target": "field_a" },
                    "action": { "kind": "press", "target": "btn_b" },
                    "max": 1
                }
            ]),
            json!([
                {
                    "id": "type_in",
                    "kind": "set_value",
                    "target": "field_a",
                    "effect": "change"
                },
                {
                    "id": "check_state",
                    "kind": "assert",
                    "target": "field_a",
                    "effect": "read"
                }
            ]),
        );
        let mut harness = tracked_harness(doc);
        harness.run_steps(2);
        reset_changed(&mut harness);

        // Expanding Recoveries lazily initializes `recovery.when.predicate: None` -> true.
        harness.get_by_label("Recoveries").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "lazy initialization of recovery predicate must return true"
        );
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));
        harness.get_by_label("Recoveries").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        // Expanding `set_value` step with `input: None` lazily initializes `step.input` -> true.
        harness.get_by_label("1. type_in · set_value").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "lazy initialization of step.input must return true"
        );
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        // Reference UI: key, source switch to literal (lazy literal init), text, boolean, money+integer+currency.
        set_tracked_text(&mut harness, "Reference key", "amount");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Reference source", "literal");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Literal text", "hello");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Literal type", "boolean");
        assert!(take_changed(&mut harness));

        harness
            .get_by_role_and_label(egui::accesskit::Role::CheckBox, "Literal value")
            .click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Literal value checkbox must return true"
        );

        select_combo_option(&mut harness, "Literal type", "money");
        assert!(take_changed(&mut harness));

        set_drag_value(
            &mut harness,
            "Literal integer (money uses minor units)",
            "500",
        );
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Literal currency", "USD");
        assert!(take_changed(&mut harness));

        // Collapse step 1 and expand step 2 (`assert` with `predicate: None`).
        harness.get_by_label("1. type_in · set_value").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        harness.get_by_label("2. check_state · assert").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "lazy initialization of step.predicate must return true"
        );
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        // Step reorder buttons: Move step up on index 1, then expand index 0 and Move step down.
        harness.get_by_label("Move step up").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Move step up must return true");
        assert_eq!(harness.state().doc.steps[0].id, "check_state");

        harness.get_by_label("2. type_in · set_value").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));
        harness.get_by_label("1. check_state · assert").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        harness.get_by_label("Move step down").click();
        harness.run_steps(2);
        assert!(
            take_changed(&mut harness),
            "Move step down must return true"
        );
        assert_eq!(harness.state().doc.steps[1].id, "check_state");

        harness.get_by_label("1. type_in · set_value").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));
        harness.get_by_label("2. check_state · assert").click();
        harness.run_steps(2);
        assert!(!take_changed(&mut harness));

        // Switch step kind to extract, then branch, then conclude, and edit their fields.
        set_tracked_text(&mut harness, "Step ID", "extract_val");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Step kind", "extract");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Target", "btn_b");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Business effect", "change");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Output name", "val");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Output type", "money");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Output currency", "USD");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Step kind", "branch");
        assert_eq!(harness.state().doc.steps[1].kind, "branch");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Next step (empty = sequential)", "type_in");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Otherwise step", "type_in");
        assert!(take_changed(&mut harness));

        select_combo_option(&mut harness, "Step kind", "conclude");
        assert!(take_changed(&mut harness));

        set_tracked_text(&mut harness, "Outcome", "finished");
        assert!(take_changed(&mut harness));

        harness.get_by_label("Add step").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Add step must return true");

        harness.get_by_label("Remove step").click();
        harness.run_steps(2);
        assert!(take_changed(&mut harness), "Remove step must return true");
    }

    #[test]
    fn benchmark_unmodified_frames_near_1mib_document_skips_serialization() {
        let mut targets = serde_json::Map::new();
        // 8 visual anchors x ~110 KiB base64 each ~= ~900 KiB serialized JSON (near the 1 MiB cap).
        for index in 0..8 {
            targets.insert(
                format!("anchor_{index}"),
                json!({ "visual": visual_anchor_json(110_000) }),
            );
        }
        let source = json!({
            "schema_version": 1,
            "id": "bench.large_doc",
            "revision": "1",
            "application": "jarvis-bank",
            "parameters": [
                { "name": "account_id", "type": "string", "sensitive": true },
                { "name": "amount", "type": "money", "sensitive": false }
            ],
            "targets": targets,
            "steps": [
                { "id": "click_anchor", "kind": "click", "target": "anchor_0", "effect": "change" }
            ],
            "limits": {
                "max_actions": 10,
                "active_seconds": 60,
                "observation_attempts": 2,
                "intervention_seconds": 60
            }
        });
        let doc = Document::from_compiled_source(&source.to_string()).unwrap();
        let doc_bytes = doc.source().unwrap().len();
        assert!(
            (800 * 1024..=1024 * 1024).contains(&doc_bytes),
            "benchmark document should be near 1 MiB, got {doc_bytes} bytes"
        );

        let mut harness = tracked_harness(doc);
        harness.run_steps(2);
        // Open Parameters so it renders every frame (formerly cloned + serialized twice per frame).
        harness.get_by_label("Parameters").click();
        harness.run_steps(2);
        reset_changed(&mut harness);
        reset_source_calls();

        const FRAMES: usize = 60;
        let start = std::time::Instant::now();
        for _ in 0..FRAMES {
            harness.step();
        }
        let direct_elapsed = start.elapsed();

        assert_eq!(
            harness.state().changed_frames,
            0,
            "unmodified frames must all return false"
        );
        assert_eq!(
            source_calls(),
            0,
            "regression: unmodified Document::ui frames must not call Document::source()"
        );

        // Compare against the previous double-serialization diff cost (2x Document::source() per frame).
        let baseline_start = std::time::Instant::now();
        for _ in 0..FRAMES {
            let before = harness.state().doc.source();
            let after = harness.state().doc.source();
            assert_eq!(before, after);
        }
        let baseline_diff_only_elapsed = baseline_start.elapsed();
        assert_eq!(source_calls(), FRAMES * 2);

        eprintln!(
            "editor.rs unmodified-frame benchmark ({FRAMES} frames, {doc_bytes} bytes): \
             direct widget tracking = {:?} ({:?}/frame), \
             previous 2x Document::source() diff alone = {:?} ({:?}/frame)",
            direct_elapsed,
            direct_elapsed / FRAMES as u32,
            baseline_diff_only_elapsed,
            baseline_diff_only_elapsed / FRAMES as u32,
        );
    }
}
