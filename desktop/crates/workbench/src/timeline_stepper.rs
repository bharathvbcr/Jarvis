use crate::model::{Record, State, TimelineFacetOption, TimelineFacets};
use crate::present::{
    actor_label, humanize_token, phase_label, record_kind_label, record_stage_label,
    typed_value_summary,
};
use eframe::egui;
use std::collections::BTreeMap;

/// Selects which surrounding capture is shown for a selected timeline record.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum FrameSlot {
    #[default]
    Current,
    Before,
    After,
}

/// Returns the default capture slot when selecting `record`:
/// - Observation rows default to their own capture (`Current`).
/// - Non-observation rows default to `Before`, falling back to `After` if only an
///   after-capture link is available, or `Current` (which resolves to `None`) when
///   no capture is linked.
pub fn default_frame_slot(record: &Record) -> FrameSlot {
    if record.observation.is_some() {
        FrameSlot::Current
    } else if record.before_observation_id.is_some() {
        FrameSlot::Before
    } else if record.after_observation_id.is_some() {
        FrameSlot::After
    } else {
        FrameSlot::Current
    }
}

/// Resolves the observation ID to display for `record` given the requested `slot`.
pub fn resolve_frame_id(record: &Record, slot: FrameSlot) -> Option<&str> {
    match slot {
        FrameSlot::Current => record
            .observation
            .as_ref()
            .map(|o| o.observation_id.as_str())
            .or(record.before_observation_id.as_deref())
            .or(record.after_observation_id.as_deref()),
        FrameSlot::Before => record.before_observation_id.as_deref(),
        FrameSlot::After => record.after_observation_id.as_deref(),
    }
}

/// Folds stage aliases that share one label into a single wire token, matching
/// the backend's `canonicalStageValue`.
pub(crate) fn canonical_stage_value(stage: &str) -> String {
    match stage.trim() {
        "observe" | "before" => "before".to_owned(),
        "observe_after" | "after" => "after".to_owned(),
        "action" | "dispatch" => "action".to_owned(),
        other => other.to_owned(),
    }
}

/// Maps an empty actor to the `system` token, matching the backend's
/// `canonicalActorValue`.
pub(crate) fn canonical_actor_value(actor: &str) -> String {
    match actor.trim() {
        "" => "system".to_owned(),
        other => other.to_owned(),
    }
}

/// Builds fallback facets from locally loaded records when the backend has not
/// yet supplied full-run facets (for example in legacy snapshots or unit tests).
pub fn fallback_facets_from_records(records: &[Record]) -> TimelineFacets {
    let mut kinds: BTreeMap<String, usize> = BTreeMap::new();
    let mut stages: BTreeMap<String, usize> = BTreeMap::new();
    let mut actors: BTreeMap<String, usize> = BTreeMap::new();
    for rec in records {
        if !rec.kind.is_empty() {
            *kinds.entry(rec.kind.clone()).or_default() += 1;
        }
        let stage = canonical_stage_value(&rec.stage);
        if !stage.is_empty() {
            *stages.entry(stage).or_default() += 1;
        }
        *actors.entry(canonical_actor_value(&rec.actor)).or_default() += 1;
    }
    TimelineFacets {
        kinds: build_options(kinds, record_kind_label),
        stages: build_options(stages, record_stage_label),
        actors: build_options(actors, actor_label),
    }
}

/// Builds event-kind facets from offline trace event kind tokens.
pub fn facets_from_event_kinds<'a>(kinds_iter: impl Iterator<Item = &'a str>) -> TimelineFacets {
    let mut kinds: BTreeMap<String, usize> = BTreeMap::new();
    for kind in kinds_iter {
        if !kind.is_empty() {
            *kinds.entry(kind.to_owned()).or_default() += 1;
        }
    }
    TimelineFacets {
        kinds: build_options(kinds, humanize_token),
        stages: Vec::new(),
        actors: Vec::new(),
    }
}

pub(crate) fn build_options(
    counts: BTreeMap<String, usize>,
    label_fn: fn(&str) -> String,
) -> Vec<TimelineFacetOption> {
    let mut out: Vec<TimelineFacetOption> = counts
        .into_iter()
        .map(|(value, count)| {
            let label = label_fn(&value);
            TimelineFacetOption {
                value,
                label,
                count,
            }
        })
        .collect();
    out.sort_by(|a, b| {
        a.label
            .to_lowercase()
            .cmp(&b.label.to_lowercase())
            .then_with(|| a.value.cmp(&b.value))
    });
    out
}

/// Renders a single facet `ComboBox` bound to canonical wire token `selected_value`
/// while displaying backend-provided plain-language labels and counts.
pub fn facet_combo_box(
    ui: &mut egui::Ui,
    id_salt: &str,
    label: &str,
    selected_value: &mut String,
    options: &[TimelineFacetOption],
) -> bool {
    let mut changed = false;
    let selected_text = if selected_value.is_empty() {
        format!("{label}: All")
    } else if let Some(opt) = options.iter().find(|o| o.value == *selected_value) {
        format!("{label}: {}", opt.label)
    } else {
        format!("{label}: {}", selected_value)
    };
    egui::ComboBox::new(id_salt, label)
        .selected_text(selected_text)
        .show_ui(ui, |ui| {
            if ui
                .selectable_label(selected_value.is_empty(), format!("All {label}s"))
                .clicked()
                && !selected_value.is_empty()
            {
                selected_value.clear();
                changed = true;
            }
            for opt in options {
                let text = if opt.count > 0 {
                    format!("{} ({})", opt.label, opt.count)
                } else {
                    opt.label.clone()
                };
                let is_selected = *selected_value == opt.value;
                if ui.selectable_label(is_selected, text).clicked() && !is_selected {
                    *selected_value = opt.value.clone();
                    changed = true;
                }
            }
        });
    changed
}

/// Renders Before / Action (Capture) / After frame-switch controls for a selected
/// live timeline record. Returns `Some(new_slot)` when the operator switches slots.
pub fn frame_slot_switcher_ui(
    ui: &mut egui::Ui,
    record: &Record,
    active_slot: FrameSlot,
) -> Option<FrameSlot> {
    let has_current = record.observation.is_some();
    let has_before = record.before_observation_id.is_some();
    let has_after = record.after_observation_id.is_some();
    if !has_before && !has_after {
        return None;
    }
    let mut switched = None;
    ui.horizontal(|ui| {
        ui.small("Frame:");
        if ui
            .add_enabled(
                has_before,
                egui::Button::new("Before").selected(active_slot == FrameSlot::Before),
            )
            .clicked()
        {
            switched = Some(FrameSlot::Before);
        }
        if has_current
            && ui
                .add(egui::Button::new("Capture").selected(active_slot == FrameSlot::Current))
                .clicked()
        {
            switched = Some(FrameSlot::Current);
        }
        if ui
            .add_enabled(
                has_after,
                egui::Button::new("After").selected(active_slot == FrameSlot::After),
            )
            .clicked()
        {
            switched = Some(FrameSlot::After);
        }
    });
    switched
}

/// Output from rendering `TimelineStepper`.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct StepperResponse {
    pub selection_changed: bool,
}

/// Shared timeline list + Previous/Next + keyboard Up/Down stepper used by both
/// live runs (`Workbench::run_ui`) and offline traces (`trace_summary_ui`).
pub struct TimelineStepper<'a> {
    pub id_salt: &'a str,
    pub max_height: f32,
    pub empty_message: &'a str,
    pub keyboard_enabled: bool,
}

impl<'a> TimelineStepper<'a> {
    pub fn show(
        &self,
        ui: &mut egui::Ui,
        labels: &[String],
        selected: &mut Option<usize>,
    ) -> StepperResponse {
        let mut selection_changed = false;
        let len = labels.len();

        // Clamp stale selection if the underlying slice shrank.
        if selected.is_some_and(|idx| idx >= len) {
            *selected = None;
        }

        // Step controls bar: Previous / Next + step position indicator.
        ui.horizontal(|ui| {
            let can_prev = matches!(*selected, Some(idx) if idx > 0);
            let can_next = match *selected {
                None => len > 0,
                Some(idx) => idx + 1 < len,
            };
            if ui
                .add_enabled(can_prev, egui::Button::new("Previous step"))
                .clicked()
                && let Some(idx) = *selected
                && idx > 0
            {
                *selected = Some(idx - 1);
                selection_changed = true;
            }
            if ui
                .add_enabled(can_next, egui::Button::new("Next step"))
                .clicked()
            {
                let next = match *selected {
                    None => 0,
                    Some(idx) => (idx + 1).min(len.saturating_sub(1)),
                };
                if *selected != Some(next) {
                    *selected = Some(next);
                    selection_changed = true;
                }
            }
            match *selected {
                Some(idx) => {
                    ui.small(format!("Step {} / {}  (↑ / ↓)", idx + 1, len));
                }
                None => {
                    ui.small(format!("{len} step(s)  (↑ / ↓)"));
                }
            }
        });

        // Keyboard Up/Down stepping — strictly ignored when any egui text field
        // or other widget holds keyboard focus.
        if self.keyboard_enabled && len > 0 && !ui.ctx().egui_wants_keyboard_input() {
            let (down, up) = ui.input(|i| {
                (
                    i.key_pressed(egui::Key::ArrowDown),
                    i.key_pressed(egui::Key::ArrowUp),
                )
            });
            if down {
                let next = match *selected {
                    None => 0,
                    Some(idx) => (idx + 1).min(len - 1),
                };
                if *selected != Some(next) {
                    *selected = Some(next);
                    selection_changed = true;
                }
            } else if up {
                let prev = match *selected {
                    None => len - 1,
                    Some(idx) => idx.saturating_sub(1),
                };
                if *selected != Some(prev) {
                    *selected = Some(prev);
                    selection_changed = true;
                }
            }
        }

        if len == 0 {
            ui.small(self.empty_message);
            return StepperResponse { selection_changed };
        }

        egui::ScrollArea::vertical()
            .id_salt(self.id_salt)
            .max_height(self.max_height)
            .show_rows(
                ui,
                ui.text_style_height(&egui::TextStyle::Body),
                len,
                |ui, range| {
                    for index in range {
                        let is_selected = *selected == Some(index);
                        if ui.selectable_label(is_selected, &labels[index]).clicked() {
                            *selected = Some(index);
                            selection_changed = true;
                        }
                    }
                },
            );

        StepperResponse { selection_changed }
    }
}

/// Renders a per-step reconstructed workflow state diff table (`before` -> `after`).
pub fn state_diff_ui(ui: &mut egui::Ui, id_salt: &str, before: &State, after: &State) {
    ui.strong("Per-step reconstructed state diff");
    egui::Grid::new(id_salt).striped(true).show(ui, |ui| {
        for heading in ["Field", "Before", "After", "Status"] {
            ui.strong(heading);
        }
        ui.end_row();
        let rows = [
            (
                "Phase",
                phase_label(&before.phase),
                phase_label(&after.phase),
                before.phase != after.phase,
            ),
            (
                "Epoch",
                before.epoch.to_string(),
                after.epoch.to_string(),
                before.epoch != after.epoch,
            ),
            (
                "Event sequence",
                before.sequence.to_string(),
                after.sequence.to_string(),
                before.sequence != after.sequence,
            ),
            (
                "Step index",
                before.step_index.to_string(),
                after.step_index.to_string(),
                before.step_index != after.step_index,
            ),
            (
                "Observation",
                display_or_dash(&before.observation.id),
                display_or_dash(&after.observation.id),
                before.observation.id != after.observation.id,
            ),
            (
                "Reason",
                display_or_dash(&before.reason),
                display_or_dash(&after.reason),
                before.reason != after.reason,
            ),
        ];
        for (field, b_val, a_val, changed) in rows {
            ui.label(field);
            ui.label(b_val);
            if changed {
                ui.strong(a_val);
                ui.colored_label(egui::Color32::from_rgb(190, 120, 20), "Changed");
            } else {
                ui.label(a_val);
                ui.small("Unchanged");
            }
            ui.end_row();
        }
        // Also display any output keys that were added or changed in this step.
        let mut keys: Vec<String> = Vec::new();
        if let Some(m) = &before.outputs {
            keys.extend(m.keys().cloned());
        }
        if let Some(m) = &after.outputs {
            for k in m.keys() {
                if !keys.contains(k) {
                    keys.push(k.clone());
                }
            }
        }
        keys.sort();
        for key in keys {
            let b_val = before
                .outputs
                .as_ref()
                .and_then(|m| m.get(&key))
                .map(typed_value_summary)
                .unwrap_or_else(|| "—".into());
            let a_val = after
                .outputs
                .as_ref()
                .and_then(|m| m.get(&key))
                .map(typed_value_summary)
                .unwrap_or_else(|| "—".into());
            let changed = b_val != a_val;
            ui.label(format!("Output: {key}"));
            ui.label(b_val);
            if changed {
                ui.strong(a_val);
                ui.colored_label(egui::Color32::from_rgb(190, 120, 20), "Changed");
            } else {
                ui.label(a_val);
                ui.small("Unchanged");
            }
            ui.end_row();
        }
    });
}

fn display_or_dash(s: &str) -> String {
    if s.is_empty() {
        "—".into()
    } else {
        s.to_owned()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn frame_slot_defaults_and_resolves_before_after_links() {
        let non_obs: Record = serde_json::from_value(json!({
            "kind": "action",
            "stage": "dispatch",
            "action_id": "act-1",
            "actor": "automation",
            "epoch": 1,
            "before_observation_id": "obs-before",
            "after_observation_id": "obs-after"
        }))
        .unwrap();
        assert_eq!(default_frame_slot(&non_obs), FrameSlot::Before);
        assert_eq!(
            resolve_frame_id(&non_obs, FrameSlot::Before),
            Some("obs-before")
        );
        assert_eq!(
            resolve_frame_id(&non_obs, FrameSlot::After),
            Some("obs-after")
        );

        let only_after: Record = serde_json::from_value(json!({
            "kind": "action",
            "stage": "dispatch",
            "action_id": "act-2",
            "actor": "automation",
            "epoch": 1,
            "after_observation_id": "obs-after"
        }))
        .unwrap();
        assert_eq!(default_frame_slot(&only_after), FrameSlot::After);
        assert_eq!(resolve_frame_id(&only_after, FrameSlot::Before), None);
        assert_eq!(
            resolve_frame_id(&only_after, FrameSlot::After),
            Some("obs-after")
        );
    }

    #[test]
    fn fallback_facets_canonicalize_stages_and_include_system_actor() {
        let rec = |stage: &str, actor: &str| -> Record {
            serde_json::from_value(json!({
                "kind": "observation",
                "stage": stage,
                "action_id": "a",
                "actor": actor,
                "epoch": 1
            }))
            .unwrap()
        };
        let facets = fallback_facets_from_records(&[
            rec("observe", "automation"),
            rec("before", "automation"),
            rec("observe_after", ""),
            rec("dispatch", ""),
            rec("action", "automation"),
        ]);
        let stages: Vec<(&str, &str, usize)> = facets
            .stages
            .iter()
            .map(|o| (o.value.as_str(), o.label.as_str(), o.count))
            .collect();
        assert_eq!(
            stages,
            vec![
                ("action", "Action", 2),
                ("after", "After", 1),
                ("before", "Before", 2)
            ]
        );
        let actors: Vec<(&str, &str, usize)> = facets
            .actors
            .iter()
            .map(|o| (o.value.as_str(), o.label.as_str(), o.count))
            .collect();
        assert_eq!(
            actors,
            vec![("automation", "Automation", 3), ("system", "System", 2)]
        );
    }
}
