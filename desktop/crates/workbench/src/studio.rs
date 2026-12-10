//! Modal Visual Anchor Studio with scroll-wheel zoom, drag panning, pixel grid,
//! corner-handle resizing for crop/search regions, click-point placement,
//! toggleable accessibility/match overlays, and debounced live preview validation.

use crate::editor::{PixelPoint, PixelRect};
use crate::model::{Observation, VisualMatch};
use eframe::egui;
use std::time::{Duration, Instant};

pub const MIN_CROP_SIDE: u32 = 8;
pub const MAX_CROP_SIDE: u32 = 128;
pub const PREVIEW_DEBOUNCE: Duration = Duration::from_millis(250);
const MIN_ZOOM: f32 = 0.5;
const MAX_ZOOM: f32 = 24.0;
const PIXEL_GRID_MIN_ZOOM: f32 = 6.0;
const HANDLE_RADIUS: f32 = 5.5;
const HANDLE_HIT_RADIUS: f32 = 10.0;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StudioBinding {
    pub run_id: String,
    pub observation_id: String,
    pub epoch: u64,
    pub width: u32,
    pub height: u32,
}

impl StudioBinding {
    pub fn subject(&self) -> String {
        format!("{}:{}", self.observation_id, self.epoch)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum StudioTool {
    Crop,
    Search,
    Click,
    Pan,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Corner {
    Nw,
    Ne,
    Sw,
    Se,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum TargetRect {
    Crop,
    Search,
}

#[derive(Clone, Debug)]
enum ActiveDrag {
    Pan {
        last_pointer: egui::Pos2,
    },
    CreateRect {
        target: TargetRect,
        anchor_px: (i32, i32),
    },
    ResizeCorner {
        target: TargetRect,
        corner: Corner,
        original: PixelRect,
    },
    MoveRect {
        target: TargetRect,
        start_px: (i32, i32),
        original: PixelRect,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum PreviewStatus {
    Idle,
    Pending,
    Valid {
        width: u32,
        height: u32,
        sha256: String,
    },
    Invalid(String),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PreviewRequest {
    pub binding: StudioBinding,
    pub crop: PixelRect,
    pub search: PixelRect,
    pub click: PixelPoint,
}

pub struct AnchorStudio {
    pub open: bool,
    pub binding: Option<StudioBinding>,
    pub draft_crop: PixelRect,
    pub draft_search: PixelRect,
    pub draft_click: PixelPoint,
    original: Option<(PixelRect, PixelRect, PixelPoint)>,
    pub zoom: f32,
    pub pan: egui::Vec2,
    needs_fit: bool,
    pub tool: StudioTool,
    drag: Option<ActiveDrag>,
    pub show_pixel_grid: bool,
    dirty_since: Option<Instant>,
    last_validated: Option<(PixelRect, PixelRect, PixelPoint)>,
    pub validation: PreviewStatus,
}

impl Default for AnchorStudio {
    fn default() -> Self {
        Self {
            open: false,
            binding: None,
            draft_crop: PixelRect {
                x: 0,
                y: 0,
                width: 32,
                height: 32,
            },
            draft_search: PixelRect {
                x: 0,
                y: 0,
                width: 128,
                height: 128,
            },
            draft_click: PixelPoint { x: 16, y: 16 },
            original: None,
            zoom: 1.0,
            pan: egui::Vec2::ZERO,
            needs_fit: true,
            tool: StudioTool::Crop,
            drag: None,
            show_pixel_grid: true,
            dirty_since: None,
            last_validated: None,
            validation: PreviewStatus::Idle,
        }
    }
}

impl AnchorStudio {
    pub fn open_for(
        &mut self,
        binding: StudioBinding,
        crop: PixelRect,
        search: PixelRect,
        click: PixelPoint,
    ) {
        let clamped_crop = clamp_crop(crop.clone(), binding.width, binding.height);
        let clamped_search =
            clamp_search(search.clone(), &clamped_crop, binding.width, binding.height);
        let clamped_click = clamp_click(click.clone(), &clamped_crop);
        self.original = Some((crop, search, click));
        self.binding = Some(binding);
        self.draft_crop = clamped_crop;
        self.draft_search = clamped_search;
        self.draft_click = clamped_click;
        self.open = true;
        self.needs_fit = true;
        self.drag = None;
        self.last_validated = None;
        self.validation = PreviewStatus::Idle;
        self.dirty_since = Some(Instant::now());
    }

    pub fn close(&mut self) {
        self.open = false;
        self.drag = None;
        self.dirty_since = None;
    }

    /// Resets and closes the studio whenever the active run, observation ID, or
    /// control epoch changes (or becomes unavailable). Returns `true` if stale
    /// state was discarded.
    pub fn reset_if_stale(&mut self, current: Option<&StudioBinding>) -> bool {
        if self.binding.as_ref() == current {
            return false;
        }
        let had_state = self.open || self.binding.is_some();
        self.open = false;
        self.binding = None;
        self.original = None;
        self.drag = None;
        self.dirty_since = None;
        self.last_validated = None;
        self.validation = PreviewStatus::Idle;
        had_state
    }

    pub fn mark_dirty(&mut self) {
        self.dirty_since = Some(Instant::now());
        if !matches!(self.validation, PreviewStatus::Pending) {
            self.validation = PreviewStatus::Idle;
        }
    }

    /// Returns a debounced preview request if geometry changed and no drag is
    /// active, preventing drag gestures from flooding the backend.
    pub fn take_due_preview(
        &mut self,
        now: Instant,
        preview_busy: bool,
    ) -> Option<PreviewRequest> {
        if !self.open || self.drag.is_some() || preview_busy {
            return None;
        }
        let binding = self.binding.as_ref()?;
        let since = self.dirty_since?;
        if now.checked_duration_since(since).unwrap_or(Duration::ZERO) < PREVIEW_DEBOUNCE {
            return None;
        }
        let current = (
            self.draft_crop.clone(),
            self.draft_search.clone(),
            self.draft_click.clone(),
        );
        self.dirty_since = None;
        if self.last_validated.as_ref() == Some(&current) {
            return None;
        }
        self.last_validated = Some(current);
        self.validation = PreviewStatus::Pending;
        Some(PreviewRequest {
            binding: binding.clone(),
            crop: self.draft_crop.clone(),
            search: self.draft_search.clone(),
            click: self.draft_click.clone(),
        })
    }

    pub fn request_immediate_preview(&mut self) {
        self.last_validated = None;
        self.dirty_since = Instant::now().checked_sub(PREVIEW_DEBOUNCE);
    }

    pub fn apply_preview_result(
        &mut self,
        run_id: &str,
        subject: &str,
        status: PreviewStatus,
    ) -> bool {
        let Some(binding) = &self.binding else {
            return false;
        };
        if binding.run_id != run_id || binding.subject() != subject {
            return false;
        }
        self.validation = status;
        true
    }

    /// Renders the modal Visual Anchor Studio window and synchronizes any
    /// adjustments with `anchor_crop`, `anchor_search`, and `anchor_click`.
    #[allow(clippy::too_many_arguments)]
    pub fn show(
        &mut self,
        ctx: &egui::Context,
        observation: &Observation,
        texture: Option<&egui::TextureHandle>,
        visual_match: Option<&VisualMatch>,
        show_node_bounds: &mut bool,
        show_visual_match: &mut bool,
        anchor_crop: &mut PixelRect,
        anchor_search: &mut PixelRect,
        anchor_click: &mut PixelPoint,
        preview_supported: bool,
        preview_busy: bool,
    ) {
        if !self.open {
            return;
        }
        let Some(binding) = self.binding.clone() else {
            self.open = false;
            return;
        };
        let mut keep_open = true;
        let mut applied = false;
        let mut cancelled = false;
        let mut changed = false;

        egui::Window::new("Visual Anchor Studio")
            .id(egui::Id::new("visual-anchor-studio-modal"))
            .open(&mut keep_open)
            .collapsible(false)
            .resizable(true)
            .default_size(egui::vec2(960.0, 680.0))
            .min_size(egui::vec2(640.0, 440.0))
            .show(ctx, |ui| {
                ui.horizontal_wrapped(|ui| {
                    ui.label("Tool:");
                    ui.selectable_value(&mut self.tool, StudioTool::Crop, "Crop (8–128px)");
                    ui.selectable_value(&mut self.tool, StudioTool::Search, "Search region");
                    ui.selectable_value(&mut self.tool, StudioTool::Click, "Click point");
                    ui.selectable_value(&mut self.tool, StudioTool::Pan, "Pan");
                    ui.separator();
                    if ui.button("−").on_hover_text("Zoom out").clicked() {
                        self.zoom = (self.zoom / 1.25).clamp(MIN_ZOOM, MAX_ZOOM);
                    }
                    if ui.button("100%").clicked() {
                        self.zoom = 1.0;
                    }
                    if ui.button("Fit").clicked() {
                        self.needs_fit = true;
                    }
                    if ui.button("+").on_hover_text("Zoom in").clicked() {
                        self.zoom = (self.zoom * 1.25).clamp(MIN_ZOOM, MAX_ZOOM);
                    }
                    ui.monospace(format!("{:.0}%", self.zoom * 100.0));
                    ui.separator();
                    ui.checkbox(show_node_bounds, "Accessibility bounds");
                    ui.checkbox(show_visual_match, "Visual match");
                    ui.checkbox(&mut self.show_pixel_grid, "Pixel grid");
                    if ui.button("Expand search (+32px)").clicked() {
                        self.draft_search = expand_search_around_crop(
                            &self.draft_crop,
                            32,
                            binding.width,
                            binding.height,
                        );
                        changed = true;
                    }
                });

                ui.separator();

                // Validation status bar.
                ui.horizontal_wrapped(|ui| {
                    ui.monospace(format!(
                        "Capture {} · epoch {} · {}×{}px{}",
                        binding.observation_id,
                        binding.epoch,
                        binding.width,
                        binding.height,
                        observation
                            .window
                            .scale
                            .filter(|s| s.is_finite() && *s > 0.0)
                            .map(|s| format!(" · scale {s:.2}x"))
                            .unwrap_or_default()
                    ));
                    ui.separator();
                    match &self.validation {
                        PreviewStatus::Idle => {
                            ui.label(if preview_supported {
                                "Preview ready"
                            } else {
                                "Live preview unavailable on backend"
                            });
                        }
                        PreviewStatus::Pending => {
                            ui.colored_label(
                                egui::Color32::from_rgb(200, 150, 30),
                                "Validating selection…",
                            );
                        }
                        PreviewStatus::Valid {
                            width,
                            height,
                            sha256,
                        } => {
                            let short: String = sha256.chars().take(12).collect();
                            ui.colored_label(
                                egui::Color32::from_rgb(34, 160, 75),
                                format!("Valid template ({width}×{height} · {short}…)"),
                            );
                        }
                        PreviewStatus::Invalid(reason) => {
                            ui.colored_label(
                                egui::Color32::from_rgb(200, 45, 40),
                                format!("Rejected: {reason}"),
                            );
                        }
                    }
                    if preview_supported
                        && ui
                            .add_enabled(!preview_busy, egui::Button::new("Validate now"))
                            .clicked()
                    {
                        self.request_immediate_preview();
                    }
                });

                ui.separator();

                // Reserve space for the bottom action bar.
                let canvas_height = (ui.available_height() - 72.0).max(220.0);
                let canvas_size = egui::vec2(ui.available_width(), canvas_height);
                let (canvas_rect, response) =
                    ui.allocate_exact_size(canvas_size, egui::Sense::click_and_drag());
                let painter = ui.painter_at(canvas_rect);
                painter.rect_filled(canvas_rect, 2.0, egui::Color32::from_rgb(22, 24, 28));

                let frame_w = binding.width.max(1) as f32;
                let frame_h = binding.height.max(1) as f32;
                if self.needs_fit {
                    let fit_x = (canvas_rect.width() - 24.0).max(32.0) / frame_w;
                    let fit_y = (canvas_rect.height() - 24.0).max(32.0) / frame_h;
                    self.zoom = fit_x.min(fit_y).clamp(MIN_ZOOM, MAX_ZOOM);
                    let img_size = egui::vec2(frame_w * self.zoom, frame_h * self.zoom);
                    self.pan = (canvas_rect.size() - img_size) * 0.5;
                    self.needs_fit = false;
                }

                // Scroll-wheel zoom anchored at cursor.
                if response.hovered() {
                    let scroll = ui.input(|i| i.smooth_scroll_delta.y);
                    if scroll.abs() > 0.1 {
                        let factor = (scroll * 0.004).exp();
                        let old_zoom = self.zoom;
                        let new_zoom = (old_zoom * factor).clamp(MIN_ZOOM, MAX_ZOOM);
                        if (new_zoom - old_zoom).abs() > f32::EPSILON {
                            let pointer = ui
                                .input(|i| i.pointer.hover_pos())
                                .unwrap_or_else(|| canvas_rect.center());
                            let local = pointer - canvas_rect.min;
                            let img_pt = (local - self.pan) / old_zoom;
                            self.zoom = new_zoom;
                            self.pan = local - img_pt * new_zoom;
                        }
                    }
                }

                let img_origin = canvas_rect.min + self.pan;
                let img_rect = egui::Rect::from_min_size(
                    img_origin,
                    egui::vec2(frame_w * self.zoom, frame_h * self.zoom),
                );

                // Pointer interaction: handles, drag create/resize/move, click placement, pan.
                let pointer_pos = response.interact_pointer_pos();
                let shift_held = ui.input(|i| i.modifiers.shift);
                let middle_down = ui.input(|i| i.pointer.middle_down());
                let primary_pressed = ui.input(|i| i.pointer.primary_pressed());
                let primary_down = ui.input(|i| i.pointer.primary_down());

                if response.hovered()
                    && (middle_down || (primary_pressed && self.drag.is_none()))
                    && let Some(pos) = pointer_pos
                {
                    if middle_down || shift_held || self.tool == StudioTool::Pan {
                        self.drag = Some(ActiveDrag::Pan { last_pointer: pos });
                    } else if let Some((target, corner)) = hit_test_handles(
                        pos,
                        img_origin,
                        self.zoom,
                        &self.draft_crop,
                        &self.draft_search,
                    ) {
                        let original = match target {
                            TargetRect::Crop => self.draft_crop.clone(),
                            TargetRect::Search => self.draft_search.clone(),
                        };
                        self.drag = Some(ActiveDrag::ResizeCorner {
                            target,
                            corner,
                            original,
                        });
                    } else {
                        let px = screen_to_pixel(pos, img_origin, self.zoom);
                        match self.tool {
                            StudioTool::Click => {
                                if let Some(click) = click_inside_crop(px, &self.draft_crop) {
                                    self.draft_click = click;
                                    changed = true;
                                }
                            }
                            StudioTool::Crop => {
                                if pixel_in_rect(px, &self.draft_crop) {
                                    self.drag = Some(ActiveDrag::MoveRect {
                                        target: TargetRect::Crop,
                                        start_px: px,
                                        original: self.draft_crop.clone(),
                                    });
                                } else {
                                    self.drag = Some(ActiveDrag::CreateRect {
                                        target: TargetRect::Crop,
                                        anchor_px: px,
                                    });
                                }
                            }
                            StudioTool::Search => {
                                if pixel_in_rect(px, &self.draft_search)
                                    && !pixel_in_rect(px, &self.draft_crop)
                                {
                                    self.drag = Some(ActiveDrag::MoveRect {
                                        target: TargetRect::Search,
                                        start_px: px,
                                        original: self.draft_search.clone(),
                                    });
                                } else {
                                    self.drag = Some(ActiveDrag::CreateRect {
                                        target: TargetRect::Search,
                                        anchor_px: px,
                                    });
                                }
                            }
                            StudioTool::Pan => {
                                self.drag = Some(ActiveDrag::Pan { last_pointer: pos });
                            }
                        }
                    }
                }

                if let Some(active) = self.drag.clone() {
                    if primary_down || middle_down {
                        if let Some(pos) = ui.input(|i| i.pointer.latest_pos()) {
                            let px = screen_to_pixel(pos, img_origin, self.zoom);
                            match active {
                                ActiveDrag::Pan { last_pointer } => {
                                    self.pan += pos - last_pointer;
                                    self.drag = Some(ActiveDrag::Pan { last_pointer: pos });
                                }
                                ActiveDrag::CreateRect { target, anchor_px } => {
                                    let raw = rect_from_two_points(anchor_px, px);
                                    match target {
                                        TargetRect::Crop => {
                                            self.draft_crop =
                                                clamp_crop(raw, binding.width, binding.height);
                                            self.draft_search = clamp_search(
                                                self.draft_search.clone(),
                                                &self.draft_crop,
                                                binding.width,
                                                binding.height,
                                            );
                                            self.draft_click = clamp_click(
                                                self.draft_click.clone(),
                                                &self.draft_crop,
                                            );
                                        }
                                        TargetRect::Search => {
                                            self.draft_search = clamp_search(
                                                raw,
                                                &self.draft_crop,
                                                binding.width,
                                                binding.height,
                                            );
                                        }
                                    }
                                    changed = true;
                                }
                                ActiveDrag::ResizeCorner {
                                    target,
                                    corner,
                                    original,
                                } => {
                                    match target {
                                        TargetRect::Crop => {
                                            let max_w = MAX_CROP_SIDE.min(binding.width).max(1);
                                            let max_h = MAX_CROP_SIDE.min(binding.height).max(1);
                                            let min_w = MIN_CROP_SIDE.min(max_w);
                                            let min_h = MIN_CROP_SIDE.min(max_h);
                                            self.draft_crop = resize_rect_from_corner(
                                                &original,
                                                corner,
                                                px,
                                                min_w,
                                                max_w,
                                                min_h,
                                                max_h,
                                                binding.width,
                                                binding.height,
                                            );
                                            self.draft_search = clamp_search(
                                                self.draft_search.clone(),
                                                &self.draft_crop,
                                                binding.width,
                                                binding.height,
                                            );
                                            self.draft_click = clamp_click(
                                                self.draft_click.clone(),
                                                &self.draft_crop,
                                            );
                                        }
                                        TargetRect::Search => {
                                            let resized = resize_rect_from_corner(
                                                &original,
                                                corner,
                                                px,
                                                self.draft_crop.width.max(1),
                                                binding.width.max(1),
                                                self.draft_crop.height.max(1),
                                                binding.height.max(1),
                                                binding.width,
                                                binding.height,
                                            );
                                            self.draft_search = clamp_search(
                                                resized,
                                                &self.draft_crop,
                                                binding.width,
                                                binding.height,
                                            );
                                        }
                                    }
                                    changed = true;
                                }
                                ActiveDrag::MoveRect {
                                    target,
                                    start_px,
                                    original,
                                } => {
                                    let dx = px.0 - start_px.0;
                                    let dy = px.1 - start_px.1;
                                    let moved = move_rect(&original, dx, dy, binding.width, binding.height);
                                    match target {
                                        TargetRect::Crop => {
                                            self.draft_crop = moved;
                                            self.draft_search = clamp_search(
                                                self.draft_search.clone(),
                                                &self.draft_crop,
                                                binding.width,
                                                binding.height,
                                            );
                                        }
                                        TargetRect::Search => {
                                            self.draft_search = clamp_search(
                                                moved,
                                                &self.draft_crop,
                                                binding.width,
                                                binding.height,
                                            );
                                        }
                                    }
                                    changed = true;
                                }
                            }
                        }
                    } else {
                        self.drag = None;
                    }
                }

                // Draw sanitized capture image.
                if let Some(tex) = texture {
                    painter.image(
                        tex.id(),
                        img_rect,
                        egui::Rect::from_min_max(egui::pos2(0.0, 0.0), egui::pos2(1.0, 1.0)),
                        egui::Color32::WHITE,
                    );
                } else {
                    painter.text(
                        canvas_rect.center(),
                        egui::Align2::CENTER_CENTER,
                        "Waiting for decoded capture texture…",
                        egui::FontId::proportional(14.0),
                        egui::Color32::LIGHT_GRAY,
                    );
                }

                // Draw pixel grid at high zoom levels.
                if self.show_pixel_grid && self.zoom >= PIXEL_GRID_MIN_ZOOM {
                    paint_pixel_grid(
                        &painter,
                        canvas_rect,
                        img_origin,
                        self.zoom,
                        binding.width,
                        binding.height,
                    );
                }

                // Draw toggleable Node.bounds and VisualMatch.matched overlays.
                paint_observation_overlays(
                    &painter,
                    img_rect,
                    observation,
                    visual_match,
                    *show_node_bounds,
                    *show_visual_match,
                );

                // Draw search region + corner handles.
                let search_screen = pixel_rect_to_screen(&self.draft_search, img_origin, self.zoom);
                painter.rect_filled(
                    search_screen,
                    0.0,
                    egui::Color32::from_rgba_unmultiplied(59, 130, 246, 22),
                );
                painter.rect_stroke(
                    search_screen,
                    0.0,
                    egui::Stroke::new(1.5, egui::Color32::from_rgb(59, 130, 246)),
                    egui::StrokeKind::Middle,
                );
                paint_corner_handles(
                    &painter,
                    search_screen,
                    egui::Color32::from_rgb(59, 130, 246),
                );

                // Draw crop region + corner handles.
                let crop_screen = pixel_rect_to_screen(&self.draft_crop, img_origin, self.zoom);
                painter.rect_filled(
                    crop_screen,
                    0.0,
                    egui::Color32::from_rgba_unmultiplied(245, 158, 11, 30),
                );
                painter.rect_stroke(
                    crop_screen,
                    0.0,
                    egui::Stroke::new(2.0, egui::Color32::from_rgb(245, 158, 11)),
                    egui::StrokeKind::Middle,
                );
                paint_corner_handles(
                    &painter,
                    crop_screen,
                    egui::Color32::from_rgb(245, 158, 11),
                );

                // Draw click-point crosshair inside crop.
                let click_center = egui::pos2(
                    img_origin.x + (self.draft_crop.x as f32 + self.draft_click.x as f32 + 0.5) * self.zoom,
                    img_origin.y + (self.draft_crop.y as f32 + self.draft_click.y as f32 + 0.5) * self.zoom,
                );
                paint_click_crosshair(&painter, click_center);

                // Coordinate summary & Apply/Cancel bar.
                ui.separator();
                let hover_text = response
                    .hover_pos()
                    .map(|p| {
                        let (px, py) = screen_to_pixel(p, img_origin, self.zoom);
                        format!("Cursor ({px}, {py})")
                    })
                    .unwrap_or_else(|| "Scroll to zoom · Shift+drag or Pan tool to pan".into());
                ui.horizontal_wrapped(|ui| {
                    ui.monospace(format!(
                        "Crop ({}, {}, {}×{})  Search ({}, {}, {}×{})  Click ({}, {})",
                        self.draft_crop.x,
                        self.draft_crop.y,
                        self.draft_crop.width,
                        self.draft_crop.height,
                        self.draft_search.x,
                        self.draft_search.y,
                        self.draft_search.width,
                        self.draft_search.height,
                        self.draft_click.x,
                        self.draft_click.y,
                    ));
                    ui.separator();
                    ui.small(hover_text);
                });
                ui.horizontal(|ui| {
                    if ui.button("Apply").clicked() {
                        applied = true;
                    }
                    if ui.button("Cancel").clicked() {
                        cancelled = true;
                    }
                });
            });

        if changed {
            *anchor_crop = self.draft_crop.clone();
            *anchor_search = self.draft_search.clone();
            *anchor_click = self.draft_click.clone();
            self.mark_dirty();
        }
        if applied {
            *anchor_crop = self.draft_crop.clone();
            *anchor_search = self.draft_search.clone();
            *anchor_click = self.draft_click.clone();
            self.close();
        } else if cancelled {
            if let Some((orig_crop, orig_search, orig_click)) = self.original.take() {
                *anchor_crop = orig_crop;
                *anchor_search = orig_search;
                *anchor_click = orig_click;
            }
            self.close();
        } else if !keep_open {
            self.close();
        }
    }
}

/// Renders toggleable `Node.bounds` and `VisualMatch.matched` overlays over any
/// rendered sanitized capture rect (used by both inline `frame_ui` and the
/// modal Visual Anchor Studio).
pub fn paint_observation_overlays(
    painter: &egui::Painter,
    image_rect: egui::Rect,
    observation: &Observation,
    visual_match: Option<&VisualMatch>,
    show_node_bounds: bool,
    show_visual_match: bool,
) {
    let fw = observation.screenshot.width;
    let fh = observation.screenshot.height;
    if fw == 0 || fh == 0 {
        return;
    }
    let sx = image_rect.width() / fw as f32;
    let sy = image_rect.height() / fh as f32;
    if show_node_bounds {
        for node in &observation.nodes {
            let Some(bounds) = &node.bounds else {
                continue;
            };
            let Some([x0, y0, x1, y1]) =
                observation.window.project_bounds_to_pixels(bounds, fw, fh)
            else {
                continue;
            };
            let rect = egui::Rect::from_min_max(
                egui::pos2(image_rect.min.x + x0 * sx, image_rect.min.y + y0 * sy),
                egui::pos2(image_rect.min.x + x1 * sx, image_rect.min.y + y1 * sy),
            );
            let redacted = node.value.as_deref() == Some("[REDACTED]");
            let (stroke_color, fill_color) = if redacted {
                (
                    egui::Color32::from_rgb(220, 60, 60),
                    egui::Color32::from_rgba_unmultiplied(220, 60, 60, 32),
                )
            } else {
                (
                    egui::Color32::from_rgba_unmultiplied(56, 189, 248, 175),
                    egui::Color32::TRANSPARENT,
                )
            };
            if fill_color != egui::Color32::TRANSPARENT {
                painter.rect_filled(rect, 0.0, fill_color);
            }
            painter.rect_stroke(
                rect,
                0.0,
                egui::Stroke::new(if redacted { 1.5 } else { 1.0 }, stroke_color),
                egui::StrokeKind::Middle,
            );
        }
    }
    if show_visual_match && let Some(vm) = visual_match {
        let m = &vm.matched;
        let rect = egui::Rect::from_min_max(
            egui::pos2(
                image_rect.min.x + m.x as f32 * sx,
                image_rect.min.y + m.y as f32 * sy,
            ),
            egui::pos2(
                image_rect.min.x + m.x.saturating_add(m.width) as f32 * sx,
                image_rect.min.y + m.y.saturating_add(m.height) as f32 * sy,
            ),
        );
        painter.rect_filled(
            rect,
            0.0,
            egui::Color32::from_rgba_unmultiplied(34, 197, 94, 36),
        );
        painter.rect_stroke(
            rect,
            0.0,
            egui::Stroke::new(2.0, egui::Color32::from_rgb(34, 197, 94)),
            egui::StrokeKind::Middle,
        );
    }
}

pub fn paint_click_crosshair(painter: &egui::Painter, center: egui::Pos2) {
    let arm = 8.0;
    let outer = egui::Stroke::new(3.0, egui::Color32::BLACK);
    let inner = egui::Stroke::new(1.5, egui::Color32::from_rgb(244, 63, 94));
    for stroke in [outer, inner] {
        painter.line_segment(
            [
                egui::pos2(center.x - arm, center.y),
                egui::pos2(center.x + arm, center.y),
            ],
            stroke,
        );
        painter.line_segment(
            [
                egui::pos2(center.x, center.y - arm),
                egui::pos2(center.x, center.y + arm),
            ],
            stroke,
        );
    }
    painter.circle_stroke(center, 3.5, egui::Stroke::new(1.5, egui::Color32::WHITE));
}

fn paint_pixel_grid(
    painter: &egui::Painter,
    canvas_rect: egui::Rect,
    img_origin: egui::Pos2,
    zoom: f32,
    frame_w: u32,
    frame_h: u32,
) {
    let stroke = egui::Stroke::new(0.5, egui::Color32::from_rgba_unmultiplied(255, 255, 255, 36));
    let x_start = ((canvas_rect.min.x - img_origin.x) / zoom)
        .floor()
        .max(0.0) as u32;
    let x_end = ((canvas_rect.max.x - img_origin.x) / zoom)
        .ceil()
        .min(frame_w as f32) as u32;
    let y_start = ((canvas_rect.min.y - img_origin.y) / zoom)
        .floor()
        .max(0.0) as u32;
    let y_end = ((canvas_rect.max.y - img_origin.y) / zoom)
        .ceil()
        .min(frame_h as f32) as u32;
    let top = img_origin.y + y_start as f32 * zoom;
    let bottom = img_origin.y + y_end as f32 * zoom;
    for x in x_start..=x_end {
        let sx = img_origin.x + x as f32 * zoom;
        painter.line_segment([egui::pos2(sx, top), egui::pos2(sx, bottom)], stroke);
    }
    let left = img_origin.x + x_start as f32 * zoom;
    let right = img_origin.x + x_end as f32 * zoom;
    for y in y_start..=y_end {
        let sy = img_origin.y + y as f32 * zoom;
        painter.line_segment([egui::pos2(left, sy), egui::pos2(right, sy)], stroke);
    }
}

fn paint_corner_handles(painter: &egui::Painter, rect: egui::Rect, color: egui::Color32) {
    for pt in [
        rect.left_top(),
        rect.right_top(),
        rect.left_bottom(),
        rect.right_bottom(),
    ] {
        let handle = egui::Rect::from_center_size(pt, egui::vec2(HANDLE_RADIUS * 2.0, HANDLE_RADIUS * 2.0));
        painter.rect_filled(handle, 1.0, egui::Color32::WHITE);
        painter.rect_stroke(handle, 1.0, egui::Stroke::new(1.5, color), egui::StrokeKind::Middle);
    }
}

fn hit_test_handles(
    pointer: egui::Pos2,
    img_origin: egui::Pos2,
    zoom: f32,
    crop: &PixelRect,
    search: &PixelRect,
) -> Option<(TargetRect, Corner)> {
    // Crop handles take priority over search handles so small icons are easy to resize.
    for (target, rect) in [(TargetRect::Crop, crop), (TargetRect::Search, search)] {
        let screen = pixel_rect_to_screen(rect, img_origin, zoom);
        for (corner, pt) in [
            (Corner::Nw, screen.left_top()),
            (Corner::Ne, screen.right_top()),
            (Corner::Sw, screen.left_bottom()),
            (Corner::Se, screen.right_bottom()),
        ] {
            if pointer.distance(pt) <= HANDLE_HIT_RADIUS {
                return Some((target, corner));
            }
        }
    }
    None
}

fn pixel_rect_to_screen(rect: &PixelRect, img_origin: egui::Pos2, zoom: f32) -> egui::Rect {
    egui::Rect::from_min_size(
        egui::pos2(
            img_origin.x + rect.x as f32 * zoom,
            img_origin.y + rect.y as f32 * zoom,
        ),
        egui::vec2(rect.width as f32 * zoom, rect.height as f32 * zoom),
    )
}

fn screen_to_pixel(pos: egui::Pos2, img_origin: egui::Pos2, zoom: f32) -> (i32, i32) {
    let x = ((pos.x - img_origin.x) / zoom).floor() as i32;
    let y = ((pos.y - img_origin.y) / zoom).floor() as i32;
    (x, y)
}

fn pixel_in_rect(px: (i32, i32), rect: &PixelRect) -> bool {
    px.0 >= rect.x as i32
        && px.1 >= rect.y as i32
        && px.0 < rect.x.saturating_add(rect.width) as i32
        && px.1 < rect.y.saturating_add(rect.height) as i32
}

fn rect_from_two_points(a: (i32, i32), b: (i32, i32)) -> PixelRect {
    let x0 = a.0.min(b.0).max(0) as u32;
    let y0 = a.1.min(b.1).max(0) as u32;
    let x1 = a.0.max(b.0).max(0) as u32;
    let y1 = a.1.max(b.1).max(0) as u32;
    PixelRect {
        x: x0,
        y: y0,
        width: x1.saturating_sub(x0).max(1),
        height: y1.saturating_sub(y0).max(1),
    }
}

pub fn clamp_crop(mut rect: PixelRect, frame_w: u32, frame_h: u32) -> PixelRect {
    let max_w = MAX_CROP_SIDE.min(frame_w).max(1);
    let max_h = MAX_CROP_SIDE.min(frame_h).max(1);
    let min_w = MIN_CROP_SIDE.min(max_w);
    let min_h = MIN_CROP_SIDE.min(max_h);
    rect.width = rect.width.clamp(min_w, max_w);
    rect.height = rect.height.clamp(min_h, max_h);
    rect.x = rect.x.min(frame_w.saturating_sub(rect.width));
    rect.y = rect.y.min(frame_h.saturating_sub(rect.height));
    rect
}

pub fn clamp_search(
    mut search: PixelRect,
    crop: &PixelRect,
    frame_w: u32,
    frame_h: u32,
) -> PixelRect {
    let crop_right = crop.x.saturating_add(crop.width).min(frame_w);
    let crop_bottom = crop.y.saturating_add(crop.height).min(frame_h);
    let mut right = search.x.saturating_add(search.width).min(frame_w);
    let mut bottom = search.y.saturating_add(search.height).min(frame_h);
    search.x = search.x.min(crop.x);
    search.y = search.y.min(crop.y);
    right = right.max(crop_right).min(frame_w);
    bottom = bottom.max(crop_bottom).min(frame_h);
    search.width = right.saturating_sub(search.x).max(crop.width).min(frame_w);
    search.height = bottom
        .saturating_sub(search.y)
        .max(crop.height)
        .min(frame_h);
    search.x = search.x.min(frame_w.saturating_sub(search.width));
    search.y = search.y.min(frame_h.saturating_sub(search.height));
    search
}

pub fn clamp_click(click: PixelPoint, crop: &PixelRect) -> PixelPoint {
    PixelPoint {
        x: click.x.min(crop.width.saturating_sub(1)),
        y: click.y.min(crop.height.saturating_sub(1)),
    }
}

pub fn expand_search_around_crop(
    crop: &PixelRect,
    pad: u32,
    frame_w: u32,
    frame_h: u32,
) -> PixelRect {
    let x0 = crop.x.saturating_sub(pad);
    let y0 = crop.y.saturating_sub(pad);
    let x1 = crop.x.saturating_add(crop.width).saturating_add(pad).min(frame_w);
    let y1 = crop.y.saturating_add(crop.height).saturating_add(pad).min(frame_h);
    clamp_search(
        PixelRect {
            x: x0,
            y: y0,
            width: x1.saturating_sub(x0),
            height: y1.saturating_sub(y0),
        },
        crop,
        frame_w,
        frame_h,
    )
}

fn click_inside_crop(px: (i32, i32), crop: &PixelRect) -> Option<PixelPoint> {
    if !pixel_in_rect(px, crop) {
        return None;
    }
    Some(clamp_click(
        PixelPoint {
            x: (px.0 - crop.x as i32).max(0) as u32,
            y: (px.1 - crop.y as i32).max(0) as u32,
        },
        crop,
    ))
}

fn move_rect(orig: &PixelRect, dx: i32, dy: i32, frame_w: u32, frame_h: u32) -> PixelRect {
    let max_x = frame_w.saturating_sub(orig.width) as i32;
    let max_y = frame_h.saturating_sub(orig.height) as i32;
    PixelRect {
        x: (orig.x as i32 + dx).clamp(0, max_x) as u32,
        y: (orig.y as i32 + dy).clamp(0, max_y) as u32,
        width: orig.width,
        height: orig.height,
    }
}

#[allow(clippy::too_many_arguments)]
pub fn resize_rect_from_corner(
    orig: &PixelRect,
    corner: Corner,
    target_px: (i32, i32),
    min_w: u32,
    max_w: u32,
    min_h: u32,
    max_h: u32,
    frame_w: u32,
    frame_h: u32,
) -> PixelRect {
    let orig_left = orig.x as i32;
    let orig_top = orig.y as i32;
    let orig_right = orig.x.saturating_add(orig.width) as i32;
    let orig_bottom = orig.y.saturating_add(orig.height) as i32;
    let fw = frame_w as i32;
    let fh = frame_h as i32;
    let tx = target_px.0.clamp(0, fw);
    let ty = target_px.1.clamp(0, fh);

    let (left, right) = match corner {
        Corner::Nw | Corner::Sw => {
            let max_left = orig_right - min_w as i32;
            let min_left = (orig_right - max_w as i32).max(0);
            (tx.clamp(min_left, max_left), orig_right)
        }
        Corner::Ne | Corner::Se => {
            let min_right = orig_left + min_w as i32;
            let max_right = (orig_left + max_w as i32).min(fw);
            (orig_left, tx.clamp(min_right, max_right))
        }
    };
    let (top, bottom) = match corner {
        Corner::Nw | Corner::Ne => {
            let max_top = orig_bottom - min_h as i32;
            let min_top = (orig_bottom - max_h as i32).max(0);
            (ty.clamp(min_top, max_top), orig_bottom)
        }
        Corner::Sw | Corner::Se => {
            let min_bottom = orig_top + min_h as i32;
            let max_bottom = (orig_top + max_h as i32).min(fh);
            (orig_top, ty.clamp(min_bottom, max_bottom))
        }
    };
    PixelRect {
        x: left.max(0) as u32,
        y: top.max(0) as u32,
        width: (right - left).max(1) as u32,
        height: (bottom - top).max(1) as u32,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn crop_search_and_click_clamping_enforce_bounds() {
        let crop = clamp_crop(
            PixelRect {
                x: 95,
                y: 75,
                width: 200,
                height: 4,
            },
            100,
            80,
        );
        assert_eq!(crop.width, 100);
        assert_eq!(crop.height, 8);
        assert_eq!(crop.x, 0);
        assert_eq!(crop.y, 72);

        let small_crop = clamp_crop(
            PixelRect {
                x: 40,
                y: 30,
                width: 16,
                height: 16,
            },
            100,
            80,
        );
        let search = clamp_search(
            PixelRect {
                x: 45,
                y: 35,
                width: 10,
                height: 10,
            },
            &small_crop,
            100,
            80,
        );
        assert!(search.x <= small_crop.x);
        assert!(search.y <= small_crop.y);
        assert!(search.x + search.width >= small_crop.x + small_crop.width);
        assert!(search.y + search.height >= small_crop.y + small_crop.height);

        let click = clamp_click(PixelPoint { x: 127, y: 127 }, &small_crop);
        assert_eq!(click, PixelPoint { x: 15, y: 15 });
    }

    #[test]
    fn corner_resize_respects_min_max_and_frame_limits() {
        let orig = PixelRect {
            x: 20,
            y: 20,
            width: 32,
            height: 32,
        };
        let nw = resize_rect_from_corner(&orig, Corner::Nw, (10, 12), 8, 128, 8, 128, 200, 200);
        assert_eq!(
            nw,
            PixelRect {
                x: 10,
                y: 12,
                width: 42,
                height: 40
            }
        );
        let se_too_small =
            resize_rect_from_corner(&orig, Corner::Se, (21, 21), 8, 128, 8, 128, 200, 200);
        assert_eq!(se_too_small.width, 8);
        assert_eq!(se_too_small.height, 8);
        let se_too_large =
            resize_rect_from_corner(&orig, Corner::Se, (500, 500), 8, 128, 8, 128, 200, 200);
        assert_eq!(se_too_large.width, 128);
        assert_eq!(se_too_large.height, 128);
    }

    #[test]
    fn preview_debounces_and_resets_on_staleness() {
        let mut studio = AnchorStudio::default();
        let binding = StudioBinding {
            run_id: "run-1".into(),
            observation_id: "obs-1".into(),
            epoch: 2,
            width: 100,
            height: 80,
        };
        studio.open_for(
            binding.clone(),
            PixelRect {
                x: 10,
                y: 10,
                width: 16,
                height: 16,
            },
            PixelRect {
                x: 0,
                y: 0,
                width: 64,
                height: 64,
            },
            PixelPoint { x: 8, y: 8 },
        );
        let now = Instant::now();
        // Immediately after open, debounce has not elapsed.
        assert!(studio.take_due_preview(now, false).is_none());
        // After debounce window, one request is emitted.
        let req = studio
            .take_due_preview(now + PREVIEW_DEBOUNCE + Duration::from_millis(5), false)
            .expect("debounced preview due");
        assert_eq!(req.binding, binding);
        // Same geometry does not re-emit.
        assert!(
            studio
                .take_due_preview(now + Duration::from_secs(2), false)
                .is_none()
        );
        // Changing epoch discards stale studio draft and closes studio.
        let next_epoch = StudioBinding {
            epoch: 3,
            ..binding
        };
        assert!(studio.reset_if_stale(Some(&next_epoch)));
        assert!(!studio.open);
        assert!(studio.binding.is_none());
    }
}
