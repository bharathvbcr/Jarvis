use eframe::egui;
use serde::Deserialize;
use serde_json::Value;

#[derive(Clone, Copy, PartialEq, Eq, Default)]
pub enum InspectorMode {
    #[default]
    Summary,
    RawJson,
}

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct Presentation {
    pub title: String,
    pub severity: String,
    pub summary: String,
    pub metadata: Vec<PresentationKV>,
    pub sections: Vec<PresentationSection>,
    pub remediation: Vec<String>,
}

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct PresentationKV {
    pub label: String,
    pub value: String,
    pub badge: String,
    pub severity: String,
}

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct PresentationSection {
    pub kind: String,
    pub title: String,
    pub severity: String,
    pub body: String,
    pub items: Vec<PresentationCheckItem>,
    pub columns: Vec<String>,
    pub rows: Vec<PresentationTableRow>,
}

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct PresentationCheckItem {
    pub label: String,
    pub status: String,
    pub severity: String,
    pub detail: String,
    pub remediation: String,
}

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct PresentationTableRow {
    pub cells: Vec<String>,
    pub badge: String,
    pub severity: String,
}

pub fn extract_presentation(value: &Value) -> Option<Presentation> {
    let raw = value.get("presentation")?;
    if raw.is_null() {
        return None;
    }
    serde_json::from_value(raw.clone()).ok()
}

pub fn summary_line(value: &Value) -> Option<(String, String)> {
    let p = extract_presentation(value)?;
    let text = if !p.summary.is_empty() {
        p.summary
    } else {
        p.title
    };
    Some((p.severity, text))
}

pub fn display_operation(backend_label: &str, op: &str) -> String {
    if !backend_label.is_empty() {
        return backend_label.to_owned();
    }
    match op {
        "jarvis.doctor" => "Diagnostics check".into(),
        "jarvis.evidence.verify" => "Evidence verification".into(),
        "jarvis.evidence.export" => "Evidence export".into(),
        "jarvis.frame.get" => "Historical frame".into(),
        "jarvis.anchor.create" => "Visual anchor".into(),
        "jarvis.catalog.list" => "Catalog refresh".into(),
        "jarvis.catalog.history" => "Promotion history".into(),
        "jarvis.catalog.promote" => "Catalog promotion".into(),
        "jarvis.capability.read" => "Load capability".into(),
        "jarvis.capability.compile" => "Compile capability".into(),
        "jarvis.run.start" => "Start session".into(),
        "jarvis.run.list" => "Session registry".into(),
        "jarvis.run.get" => "Session snapshot".into(),
        "jarvis.run.control" => "Session control".into(),
        "jarvis.run.assist" => "Assisted recovery".into(),
        "jarvis.discovery.start" => "Start discovery".into(),
        "jarvis.discovery.get" => "Discovery status".into(),
        "jarvis.trace.load" => "Load offline trace".into(),
        "jarvis.trace.replay" => "Deterministic trace replay".into(),
        "jarvis.codegen" => "Generate Go binding".into(),
        "jarvis.key.set" => "Configure Gemini credential".into(),
        _ => sentence_case(&op.trim_start_matches("jarvis.").replace(['.', '_'], " ")),
    }
}

pub fn display_job_status(backend_label: &str, status: &str) -> String {
    if !backend_label.is_empty() {
        return backend_label.to_owned();
    }
    match status {
        "pending" => "Pending".into(),
        "running" => "Running".into(),
        "succeeded" => "Completed".into(),
        "failed" => "Failed".into(),
        "cancelled" => "Cancelled".into(),
        _ => sentence_case(&status.replace('_', " ")),
    }
}

pub fn display_phase(backend_label: &str, phase: &str) -> String {
    if !backend_label.is_empty() {
        return backend_label.to_owned();
    }
    if phase.contains('_') {
        sentence_case(&phase.replace('_', " "))
    } else {
        phase.to_owned()
    }
}

pub fn display_record_kind(kind: &str) -> String {
    if kind.contains('_') {
        sentence_case(&kind.replace('_', " "))
    } else {
        kind.to_owned()
    }
}

fn sentence_case(s: &str) -> String {
    let trimmed = s.trim();
    let mut chars = trimmed.chars();
    match chars.next() {
        None => String::new(),
        Some(first) => first.to_uppercase().collect::<String>() + chars.as_str(),
    }
}

struct SeverityColors {
    bg: egui::Color32,
    border: egui::Color32,
    fg: egui::Color32,
    dot: egui::Color32,
}

fn severity_colors(severity: &str) -> SeverityColors {
    match severity {
        "ok" => SeverityColors {
            bg: egui::Color32::from_rgb(232, 248, 236),
            border: egui::Color32::from_rgb(163, 224, 177),
            fg: egui::Color32::from_rgb(0, 83, 27),
            dot: egui::Color32::from_rgb(0, 110, 38),
        },
        "warning" => SeverityColors {
            bg: egui::Color32::from_rgb(255, 244, 222),
            border: egui::Color32::from_rgb(240, 200, 120),
            fg: egui::Color32::from_rgb(122, 74, 0),
            dot: egui::Color32::from_rgb(184, 110, 0),
        },
        "error" => SeverityColors {
            bg: egui::Color32::from_rgb(255, 232, 230),
            border: egui::Color32::from_rgb(232, 170, 166),
            fg: egui::Color32::from_rgb(147, 0, 10),
            dot: egui::Color32::from_rgb(186, 26, 26),
        },
        _ => SeverityColors {
            bg: egui::Color32::from_rgb(235, 241, 252),
            border: egui::Color32::from_rgb(195, 204, 224),
            fg: egui::Color32::from_rgb(45, 55, 78),
            dot: egui::Color32::from_rgb(37, 99, 235),
        },
    }
}

pub fn severity_dot_color(severity: &str) -> egui::Color32 {
    severity_colors(severity).dot
}

fn badge(ui: &mut egui::Ui, text: &str, severity: &str) {
    let colors = severity_colors(severity);
    egui::Frame::new()
        .fill(colors.bg)
        .stroke(egui::Stroke::new(1.0, colors.border))
        .corner_radius(4.0)
        .inner_margin(egui::Margin::symmetric(7, 2))
        .show(ui, |ui| {
            ui.label(egui::RichText::new(text).small().strong().color(colors.fg));
        });
}

fn severity_banner(ui: &mut egui::Ui, severity: &str, title: &str, subtitle: &str) {
    let colors = severity_colors(severity);
    let prefix = match severity {
        "error" => "▲ ",
        "warning" => "▲ ",
        "ok" => "● ",
        _ => "ℹ ",
    };
    egui::Frame::new()
        .fill(colors.bg)
        .stroke(egui::Stroke::new(1.0, colors.border))
        .corner_radius(6.0)
        .inner_margin(egui::Margin::symmetric(10, 8))
        .show(ui, |ui| {
            ui.set_width(ui.available_width());
            ui.label(
                egui::RichText::new(format!("{prefix}{title}"))
                    .strong()
                    .color(colors.fg),
            );
            if !subtitle.is_empty() {
                ui.add_space(2.0);
                ui.label(egui::RichText::new(subtitle).small().color(colors.fg));
            }
        });
}

pub fn render_inspector_panel(
    ui: &mut egui::Ui,
    mode: &mut InspectorMode,
    open: &mut bool,
    subject_label: &str,
    value: &Value,
    empty_hint: &str,
) {
    ui.horizontal(|ui| {
        ui.heading("Inspector");
        ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
            if ui.button("×").on_hover_text("Collapse Inspector").clicked() {
                *open = false;
            }
            ui.selectable_value(mode, InspectorMode::RawJson, "Raw JSON");
            ui.selectable_value(mode, InspectorMode::Summary, "Summary");
        });
    });
    if !subject_label.is_empty() {
        ui.small(subject_label);
    }
    ui.separator();

    egui::ScrollArea::vertical()
        .id_salt("inspector-scroll")
        .show(ui, |ui| {
            if value.is_null() {
                ui.add_space(8.0);
                ui.label(empty_hint);
                return;
            }
            match *mode {
                InspectorMode::Summary => {
                    if let Some(presentation) = extract_presentation(value) {
                        render_presentation(ui, &presentation);
                    } else {
                        severity_banner(
                            ui,
                            "info",
                            "Structured summary unavailable",
                            "The connected backend response omitted presentation metadata. Use Raw JSON to inspect the full payload.",
                        );
                        ui.add_space(8.0);
                        if ui.button("Open Raw JSON").clicked() {
                            *mode = InspectorMode::RawJson;
                        }
                    }
                }
                InspectorMode::RawJson => {
                    raw_json_view(ui, value);
                }
            }
        });
}

fn render_presentation(ui: &mut egui::Ui, p: &Presentation) {
    severity_banner(ui, &p.severity, &p.title, &p.summary);

    if !p.metadata.is_empty() {
        ui.add_space(10.0);
        egui::Frame::group(ui.style())
            .corner_radius(6.0)
            .inner_margin(egui::Margin::symmetric(10, 8))
            .show(ui, |ui| {
                ui.set_width(ui.available_width());
                for (idx, kv) in p.metadata.iter().enumerate() {
                    if idx > 0 {
                        ui.separator();
                    }
                    ui.horizontal(|ui| {
                        ui.label(egui::RichText::new(&kv.label).strong());
                        ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                            if !kv.badge.is_empty() {
                                badge(ui, &kv.badge, &kv.severity);
                            } else {
                                ui.label(&kv.value);
                            }
                        });
                    });
                }
            });
    }

    for (sec_idx, section) in p.sections.iter().enumerate() {
        ui.add_space(12.0);
        if !section.title.is_empty() {
            ui.label(
                egui::RichText::new(section.title.to_uppercase())
                    .small()
                    .strong(),
            );
            ui.add_space(4.0);
        }
        match section.kind.as_str() {
            "banner" => {
                severity_banner(ui, &section.severity, &section.title, &section.body);
            }
            "callout" => {
                let colors = severity_colors(&section.severity);
                egui::Frame::new()
                    .fill(colors.bg)
                    .stroke(egui::Stroke::new(1.0, colors.border))
                    .corner_radius(6.0)
                    .inner_margin(egui::Margin::symmetric(10, 8))
                    .show(ui, |ui| {
                        ui.set_width(ui.available_width());
                        ui.label(egui::RichText::new(&section.body).color(colors.fg));
                    });
            }
            "checklist" => {
                egui::Frame::group(ui.style())
                    .corner_radius(6.0)
                    .inner_margin(egui::Margin::symmetric(10, 8))
                    .show(ui, |ui| {
                        ui.set_width(ui.available_width());
                        for (idx, item) in section.items.iter().enumerate() {
                            if idx > 0 {
                                ui.separator();
                            }
                            ui.horizontal(|ui| {
                                ui.label(egui::RichText::new(&item.label).strong());
                                ui.with_layout(
                                    egui::Layout::right_to_left(egui::Align::Center),
                                    |ui| {
                                        if !item.status.is_empty() {
                                            badge(ui, &item.status, &item.severity);
                                        }
                                    },
                                );
                            });
                            if !item.detail.is_empty() {
                                ui.label(egui::RichText::new(&item.detail).small());
                            }
                        }
                    });
            }
            "table" => {
                egui::Frame::group(ui.style())
                    .corner_radius(6.0)
                    .inner_margin(egui::Margin::symmetric(10, 8))
                    .show(ui, |ui| {
                        ui.set_width(ui.available_width());
                        if section.columns.is_empty() {
                            for (idx, row) in section.rows.iter().enumerate() {
                                if idx > 0 {
                                    ui.separator();
                                }
                                ui.horizontal(|ui| {
                                    if let Some(first) = row.cells.first() {
                                        ui.label(first);
                                    }
                                    ui.with_layout(
                                        egui::Layout::right_to_left(egui::Align::Center),
                                        |ui| {
                                            if !row.badge.is_empty() {
                                                badge(ui, &row.badge, &row.severity);
                                            } else if row.cells.len() > 1 {
                                                ui.label(row.cells[1..].join(" · "));
                                            }
                                        },
                                    );
                                });
                            }
                        } else {
                            egui::ScrollArea::horizontal()
                                .id_salt(("inspector-table", sec_idx))
                                .show(ui, |ui| {
                                    egui::Grid::new(("inspector-grid", sec_idx))
                                        .striped(true)
                                        .show(ui, |ui| {
                                            for col in &section.columns {
                                                ui.strong(col);
                                            }
                                            ui.end_row();
                                            for row in &section.rows {
                                                for cell in &row.cells {
                                                    ui.label(cell);
                                                }
                                                if !row.badge.is_empty() {
                                                    badge(ui, &row.badge, &row.severity);
                                                }
                                                ui.end_row();
                                            }
                                        });
                                });
                        }
                    });
            }
            _ => {
                if !section.body.is_empty() {
                    ui.label(&section.body);
                }
            }
        }
    }

    if !p.remediation.is_empty() {
        ui.add_space(12.0);
        ui.label(egui::RichText::new("REMEDIATION").small().strong());
        ui.add_space(4.0);
        egui::Frame::group(ui.style())
            .corner_radius(6.0)
            .inner_margin(egui::Margin::symmetric(10, 8))
            .show(ui, |ui| {
                ui.set_width(ui.available_width());
                for step in &p.remediation {
                    ui.label(format!("• {step}"));
                }
            });
    }
}

pub fn raw_json_view(ui: &mut egui::Ui, value: &Value) {
    if value.is_null() {
        ui.label("No result loaded.");
        return;
    }
    struct Preview(Vec<u8>);
    impl std::io::Write for Preview {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            if self.0.len() + bytes.len() > 128 * 1024 {
                return Err(std::io::Error::other("preview limit"));
            }
            self.0.extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let mut preview = Preview(Vec::new());
    let truncated = serde_json::to_writer_pretty(&mut preview, value).is_err();
    ui.monospace(String::from_utf8_lossy(&preview.0));
    if truncated {
        ui.label("JSON preview stopped at 128 KiB. Export the evidence for the complete data.");
    }
}
