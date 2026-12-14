//! Accessible text fields shared by the native bank and workbench.
use eframe::egui;

/// egui 0.37+ TextEdit consumes SetValue itself, but without regard to whether
/// the `Ui` is enabled and without this field's length and control-character
/// policy. So the request for this ID is always taken out of the input here,
/// before rendering, and honored only for an enabled field and a valid value, so
/// the emitted tree contains the actual updated value. The TextEdit is made
/// non-interactive while disabled so it does not advertise SetValue either.
pub fn editable_text(
    ui: &mut egui::Ui,
    label: &str,
    salt: &str,
    value: &mut String,
    max_chars: usize,
    password: bool,
) -> egui::Response {
    let id = ui.make_persistent_id(salt);
    let mut changed = false;
    let enabled = ui.is_enabled();
    ui.input_mut(|input| {
        input.consume_accesskit_action_requests(id, |request| {
            if request.action != egui::accesskit::Action::SetValue {
                return false;
            }
            if enabled
                && let Some(egui::accesskit::ActionData::Value(next)) = &request.data
                && next.chars().count() <= max_chars
                && !next.chars().any(char::is_control)
                && next.as_ref() != value
            {
                *value = next.to_string();
                changed = true;
            }
            true
        });
    });
    let label = ui.label(label);
    let mut response = ui
        .add(
            egui::TextEdit::singleline(value)
                .id(id)
                .char_limit(max_chars)
                .password(password)
                .interactive(enabled)
                .desired_width(320.0),
        )
        .labelled_by(label.id);
    if changed {
        response.mark_changed();
    }
    response
}

pub fn readonly_text(ui: &mut egui::Ui, label: &str, value: &str) {
    let label_response = ui.label(label);
    let mut immutable = value;
    let response = ui
        .add(
            egui::TextEdit::singleline(&mut immutable)
                .id_salt(label)
                .desired_width(320.0),
        )
        .labelled_by(label_response.id);
    ui.ctx()
        .accesskit_node_builder(response.id, |node| node.set_read_only());
}
