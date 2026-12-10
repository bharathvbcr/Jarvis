//! Structured editing of the canonical document. These forms never certify an
//! artifact: every change invalidates compilation and goes back to Manvi.
use base64::{Engine, engine::general_purpose::STANDARD};
use eframe::egui;
use jarvis_desktop_ui::editable_text;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::io::Cursor;

pub const MAX_TEMPLATE_SIDE: u32 = 128;
pub const MAX_TEMPLATE_BASE64_LEN: usize = 256 * 1024;
const MAX_TEMPLATE_ALLOC: u64 = 1024 * 1024;
const MAX_TEMPLATE_CACHE_ENTRIES: usize = 128;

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
    #[serde(skip)]
    template_cache: BTreeMap<String, Result<egui::TextureHandle, String>>,
    #[cfg(test)]
    #[serde(skip)]
    last_preview_rect: Option<egui::Rect>,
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
    /// Only call for source that the canonical compiler has accepted. This
    /// parser is a lossless form adapter, not another compiler.
    pub fn from_compiled_source(source: &str) -> Result<Self, String> {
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

    pub fn ui(&mut self, ui: &mut egui::Ui) -> bool {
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
                        let draft_id = ui.id().with("rename-draft");
                        let mut name = ui.data(|data| data.get_temp::<String>(draft_id)).unwrap_or_else(|| key.clone());
                        field(ui, "Target key", &mut name, 96);
                        ui.data_mut(|data| data.insert_temp(draft_id, name.clone()));
                        if name != key && ui.button("Apply target rename and update step references").clicked() { rename = Some((key.clone(), name)); }
                        if let Some(visual) = &mut target.visual {
                            #[cfg(test)]
                            let preview_rect = visual_anchor_ui(ui, &key, visual, &mut self.template_cache);
                            #[cfg(test)]
                            if preview_rect.is_some() {
                                self.last_preview_rect = preview_rect;
                            }
                            #[cfg(not(test))]
                            let _ = visual_anchor_ui(ui, &key, visual, &mut self.template_cache);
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
                                        field(ui, "Role", &mut strategy.role, 512);
                                        field(ui, "Exact accessible name", &mut strategy.name, 512);
                                        field(ui, "Stable identifier", &mut strategy.identifier, 512);
                                        field(ui, "Ancestor name", &mut strategy.ancestor, 512);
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
                                field(ui, "Role", &mut target.role, 512);
                                field(ui, "Exact accessible name", &mut target.name, 512);
                                field(ui, "Stable identifier", &mut target.identifier, 512);
                                field(ui, "Ancestor name", &mut target.ancestor, 512);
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
            if let Some((old, new)) = rename {
                if new.is_empty() || self.targets.contains_key(&new) {
                    ui.colored_label(egui::Color32::RED, "Target keys must be unique and nonempty.");
                } else if let Some(target) = self.targets.remove(&old) {
                    self.targets.insert(new.clone(), target);
                    for step in &mut self.steps { if step.target == old { step.target = new.clone(); } }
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
                        choice(ui, "Outcome kind", &mut outcome.kind, &["success", "business"]);
                        field(ui, "Description", &mut outcome.description, 512);
                        let joined = outcome.outputs.join(",");
                        let mut draft = joined.clone();
                        if field(ui, "Output names (comma-separated)", &mut draft, 512) && draft != joined {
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
                        let predicate = recovery.when.predicate.get_or_insert_with(|| Predicate {
                            op: "exists".into(),
                            ..Default::default()
                        });
                        choice(
                            ui,
                            "When predicate",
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
                .add_enabled(self.recoveries.len() < 64, egui::Button::new("Add recovery"))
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
                                choice(ui, "Business effect", &mut step.effect, &["read", "change"]);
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
                                let predicate = step.predicate.get_or_insert_with(|| Predicate {
                                    op: "exists".into(),
                                    ..Default::default()
                                });
                                choice(
                                    ui,
                                    "Predicate",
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

pub fn decode_visual_anchor_png(visual: &VisualAnchor) -> Result<egui::ColorImage, String> {
    if visual.png_base64.is_empty() {
        return Err("Template PNG data is empty.".into());
    }
    if visual.png_base64.len() > MAX_TEMPLATE_BASE64_LEN {
        return Err(format!(
            "Template PNG base64 exceeds {} bytes.",
            MAX_TEMPLATE_BASE64_LEN
        ));
    }
    if visual.width == 0
        || visual.height == 0
        || visual.width > MAX_TEMPLATE_SIDE
        || visual.height > MAX_TEMPLATE_SIDE
    {
        return Err(format!(
            "Template dimensions {}×{} exceed the 1–{} pixel limit.",
            visual.width, visual.height, MAX_TEMPLATE_SIDE
        ));
    }
    let bytes = STANDARD
        .decode(&visual.png_base64)
        .map_err(|_| "Template base64 is invalid.".to_string())?;
    let mut reader = image::ImageReader::with_format(Cursor::new(&bytes), image::ImageFormat::Png);
    let mut limits = image::Limits::default();
    limits.max_image_width = Some(visual.width.min(MAX_TEMPLATE_SIDE));
    limits.max_image_height = Some(visual.height.min(MAX_TEMPLATE_SIDE));
    limits.max_alloc = Some(MAX_TEMPLATE_ALLOC);
    reader.limits(limits);
    let decoded = reader
        .decode()
        .map_err(|_| "Template PNG decode failed or exceeded bounds.".to_string())?;
    if decoded.width() != visual.width || decoded.height() != visual.height {
        return Err(format!(
            "Template PNG dimensions {}×{} disagree with declared {}×{}.",
            decoded.width(),
            decoded.height(),
            visual.width,
            visual.height
        ));
    }
    let pixels = decoded.into_rgba8();
    Ok(egui::ColorImage::from_rgba_unmultiplied(
        [visual.width as usize, visual.height as usize],
        pixels.as_raw(),
    ))
}

fn visual_anchor_ui(
    ui: &mut egui::Ui,
    key: &str,
    visual: &mut VisualAnchor,
    cache: &mut BTreeMap<String, Result<egui::TextureHandle, String>>,
) -> Option<egui::Rect> {
    ui.label("Visual anchor · exact pixels · human approval required");
    ui.small(format!(
        "Template {} · {}×{} pixels; frame {}×{}; scale {}",
        visual.sha256, visual.width, visual.height, visual.frame_width, visual.frame_height, visual.scale
    ));
    let max_click_x = visual.width.saturating_sub(1);
    let max_click_y = visual.height.saturating_sub(1);
    visual.click.x = visual.click.x.min(max_click_x);
    visual.click.y = visual.click.y.min(max_click_y);

    let cache_key = if visual.sha256.is_empty() {
        format!("__empty_sha256:{key}")
    } else {
        visual.sha256.clone()
    };
    if !cache.contains_key(&cache_key) {
        if cache.len() >= MAX_TEMPLATE_CACHE_ENTRIES {
            cache.clear();
        }
        let entry = decode_visual_anchor_png(visual).map(|image| {
            ui.ctx().load_texture(
                format!("visual-anchor-{cache_key}"),
                image,
                egui::TextureOptions::NEAREST,
            )
        });
        cache.insert(cache_key.clone(), entry);
    }

    let mut preview_rect = None;
    match cache.get(&cache_key) {
        Some(Ok(texture)) => {
            let max_side = visual.width.max(visual.height).max(1) as f32;
            let scale = (160.0 / max_side).clamp(1.0, 4.0);
            let natural = egui::vec2(visual.width as f32 * scale, visual.height as f32 * scale);
            let fit_scale = if natural.x > 0.0 {
                (ui.available_width().max(1.0) / natural.x).min(1.0)
            } else {
                1.0
            };
            let display_size = natural * fit_scale;
            let response = ui
                .add(
                    egui::Image::new(texture)
                        .fit_to_exact_size(display_size)
                        .sense(egui::Sense::click_and_drag()),
                )
                .on_hover_text("Click or drag on the template preview to set the click offset.");
            let rect = response.rect;
            preview_rect = Some(rect);
            if (response.clicked() || response.dragged())
                && rect.width() > 0.0
                && rect.height() > 0.0
                && let Some(pos) = response.interact_pointer_pos()
            {
                let u = ((pos.x - rect.min.x) / rect.width()).clamp(0.0, 1.0);
                let v = ((pos.y - rect.min.y) / rect.height()).clamp(0.0, 1.0);
                visual.click.x = ((u * visual.width as f32).floor() as u32).min(max_click_x);
                visual.click.y = ((v * visual.height as f32).floor() as u32).min(max_click_y);
            }
            if visual.width > 0 && visual.height > 0 && rect.width() > 0.0 && rect.height() > 0.0 {
                let painter = ui.painter_at(rect);
                let cx = rect.min.x
                    + (visual.click.x as f32 + 0.5) / visual.width as f32 * rect.width();
                let cy = rect.min.y
                    + (visual.click.y as f32 + 0.5) / visual.height as f32 * rect.height();
                let center = egui::pos2(cx, cy);
                let arm = 8.0;
                let outer = egui::Stroke::new(3.0, egui::Color32::from_rgba_unmultiplied(0, 0, 0, 200));
                let inner = egui::Stroke::new(1.5, egui::Color32::from_rgb(255, 80, 60));
                for stroke in [outer, inner] {
                    painter.line_segment(
                        [egui::pos2(center.x - arm, center.y), egui::pos2(center.x + arm, center.y)],
                        stroke,
                    );
                    painter.line_segment(
                        [egui::pos2(center.x, center.y - arm), egui::pos2(center.x, center.y + arm)],
                        stroke,
                    );
                }
                painter.circle_stroke(center, 4.0, inner);
            }
        }
        Some(Err(error)) => {
            ui.colored_label(
                egui::Color32::from_rgb(180, 40, 35),
                format!("Template preview unavailable: {error}"),
            );
        }
        None => {}
    }

    rect_ui(
        ui,
        "Search region",
        &mut visual.search,
        visual.frame_width,
        visual.frame_height,
    );
    number(ui, "Click X inside template", &mut visual.click.x, 0..=max_click_x);
    number(ui, "Click Y inside template", &mut visual.click.y, 0..=max_click_y);
    ui.label("Only click steps with business effect change can use this target. Text extraction requires an accessibility target.");
    preview_rect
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

pub fn rect_ui_bounded(
    ui: &mut egui::Ui,
    label: &str,
    rect: &mut PixelRect,
    width: u32,
    height: u32,
    min_side: u32,
    max_side: u32,
) {
    let min_w = min_side.min(width.max(1));
    let max_w = max_side.min(width.max(1)).max(min_w);
    let min_h = min_side.min(height.max(1));
    let max_h = max_side.min(height.max(1)).max(min_h);
    ui.push_id(label, |ui| {
        ui.label(label);
        number(ui, "X", &mut rect.x, 0..=width.saturating_sub(1));
        number(ui, "Y", &mut rect.y, 0..=height.saturating_sub(1));
        number(ui, "Width", &mut rect.width, min_w..=max_w);
        number(ui, "Height", &mut rect.height, min_h..=max_h);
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

    fn encode_test_png(width: u32, height: u32) -> String {
        use base64::{Engine, engine::general_purpose::STANDARD};
        let mut img = image::RgbaImage::new(width, height);
        for (x, y, px) in img.enumerate_pixels_mut() {
            *px = image::Rgba([(x * 13) as u8, (y * 17) as u8, 128, 255]);
        }
        let mut buf = std::io::Cursor::new(Vec::new());
        img.write_to(&mut buf, image::ImageFormat::Png).unwrap();
        STANDARD.encode(buf.into_inner())
    }

    fn sample_visual(width: u32, height: u32, png_base64: String) -> super::VisualAnchor {
        super::VisualAnchor {
            png_base64,
            sha256: "a".repeat(64),
            width,
            height,
            frame_width: 200,
            frame_height: 120,
            window_width: 200.0,
            window_height: 120.0,
            scale: 1.0,
            search: super::PixelRect {
                x: 0,
                y: 0,
                width: 64,
                height: 64,
            },
            click: super::PixelPoint { x: 2, y: 2 },
        }
    }

    #[test]
    fn bounded_png_decode_validates_format_size_and_dimensions() {
        let valid = sample_visual(16, 12, encode_test_png(16, 12));
        let image = super::decode_visual_anchor_png(&valid).unwrap();
        assert_eq!(image.size, [16, 12]);

        let empty = sample_visual(16, 12, String::new());
        assert!(super::decode_visual_anchor_png(&empty).is_err());

        let bad_b64 = sample_visual(16, 12, "!!!not-base64!!!".into());
        assert!(super::decode_visual_anchor_png(&bad_b64).is_err());

        let non_png = sample_visual(16, 12, "aGVsbG8gd29ybGQ=".into());
        assert!(super::decode_visual_anchor_png(&non_png).is_err());

        let oversized_b64 = sample_visual(16, 12, "A".repeat(super::MAX_TEMPLATE_BASE64_LEN + 1));
        assert!(super::decode_visual_anchor_png(&oversized_b64).is_err());

        let oversized_dims = sample_visual(129, 16, encode_test_png(129, 16));
        assert!(super::decode_visual_anchor_png(&oversized_dims).is_err());

        let zero_dims = sample_visual(0, 16, encode_test_png(16, 16));
        assert!(super::decode_visual_anchor_png(&zero_dims).is_err());

        let mismatched_dims = sample_visual(12, 12, encode_test_png(16, 12));
        assert!(super::decode_visual_anchor_png(&mismatched_dims).is_err());
    }

    #[test]
    fn document_ui_decodes_caches_and_clicks_visual_anchor_preview() {
        use eframe::egui;
        use egui_kittest::{Harness, kittest::Queryable};

        let source = include_str!("../../../../examples/balance.json");
        let mut doc = Document::from_compiled_source(source).unwrap();
        doc.insert_visual("icon_btn", sample_visual(16, 16, encode_test_png(16, 16)))
            .unwrap();

        let mut harness = Harness::builder()
            .with_size(egui::vec2(800.0, 1800.0))
            .build_ui_state(
                |ui, (doc, changed): &mut (Document, bool)| {
                    egui::CentralPanel::default().show(ui, |ui| {
                        egui::ScrollArea::vertical().show(ui, |ui| {
                            if doc.ui(ui) {
                                *changed = true;
                            }
                        });
                    });
                },
                (doc, false),
            );
        harness.run_steps(2);
        harness.get_by_label("Targets").click();
        harness.run_steps(3);

        let sha = "a".repeat(64);
        assert!(
            matches!(harness.state().0.template_cache.get(&sha), Some(Ok(_))),
            "valid visual anchor texture must be cached by sha256"
        );
        let rect = harness
            .state()
            .0
            .last_preview_rect
            .expect("template preview rect should be rendered");
        // Click near 75% across, 25% down of the 16x16 template => pixel (12, 4)
        let click_pos = egui::pos2(
            rect.min.x + rect.width() * 0.75,
            rect.min.y + rect.height() * 0.25,
        );
        harness.event(egui::Event::PointerMoved(click_pos));
        harness.event(egui::Event::PointerButton {
            pos: click_pos,
            button: egui::PointerButton::Primary,
            pressed: true,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(2);
        harness.event(egui::Event::PointerButton {
            pos: click_pos,
            button: egui::PointerButton::Primary,
            pressed: false,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(2);

        let visual = harness.state().0.targets["icon_btn"]
            .visual
            .as_ref()
            .unwrap();
        assert_eq!(visual.click.x, 12);
        assert_eq!(visual.click.y, 4);
        assert!(harness.state().1, "clicking template preview must mark document changed");
    }

    #[test]
    fn document_ui_shows_inline_error_for_malformed_visual_anchor_png() {
        use eframe::egui;
        use egui_kittest::{Harness, kittest::Queryable};

        let source = include_str!("../../../../examples/balance.json");
        let mut doc = Document::from_compiled_source(source).unwrap();
        doc.insert_visual("broken_btn", sample_visual(16, 16, "not-valid-base64!!!".into()))
            .unwrap();

        let mut harness = Harness::builder()
            .with_size(egui::vec2(800.0, 900.0))
            .build_ui_state(
                |ui, doc: &mut Document| {
                    egui::CentralPanel::default().show(ui, |ui| {
                        egui::ScrollArea::vertical().show(ui, |ui| {
                            doc.ui(ui);
                        });
                    });
                },
                doc,
            );
        harness.run_steps(2);
        harness.get_by_label("Targets").click();
        harness.run_steps(3);

        let sha = "a".repeat(64);
        assert!(matches!(
            harness.state().template_cache.get(&sha),
            Some(Err(_))
        ));
        assert!(
            harness
                .query_by_label_contains("Template preview unavailable:")
                .is_some()
        );
    }
}
