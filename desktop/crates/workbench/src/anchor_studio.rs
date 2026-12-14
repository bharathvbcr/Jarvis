//! Dedicated interactive workspace for authoring new visual anchors from live
//! captures and refining existing `VisualAnchor` targets from the editor.
//!
//! All coordinates are in captured-image pixels. This studio never performs
//! local pixel matching or bypasses backend sensitive-region rejection.
use crate::editor::{PixelPoint, PixelRect, VisualAnchor};
use base64::{Engine, engine::general_purpose::STANDARD};
use eframe::egui::{self, Color32, ColorImage, CornerRadius, Pos2, Rect, Sense, Stroke, Vec2};
use std::io::Cursor;

pub const MIN_TEMPLATE_SIDE: u32 = 8;
pub const MAX_TEMPLATE_SIDE: u32 = 128;
pub const MAX_PLACEMENTS: u64 = 1_000_000;
pub const MAX_COMPARED_PIXELS: u64 = 64_000_000;
const MAX_ANCHOR_PNG_BYTES: usize = 96 * 1024;
const MAX_ANCHOR_BASE64_BYTES: usize = 160 * 1024;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ZoomMode {
    Fit,
    X1,
    X2,
    X4,
}

impl ZoomMode {
    fn label(self) -> &'static str {
        match self {
            Self::Fit => "Fit",
            Self::X1 => "1x",
            Self::X2 => "2x",
            Self::X4 => "4x",
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SearchBudget {
    pub placements: u64,
    pub compared_pixels: u64,
    pub search_too_small: bool,
    pub placements_exceeded: bool,
    pub pixels_exceeded: bool,
}

impl SearchBudget {
    pub fn within_limits(&self) -> bool {
        !self.search_too_small && !self.placements_exceeded && !self.pixels_exceeded
    }
}

/// Computes exhaustive exact-match placement and compared-pixel budgets against
/// the backend limits documented in `desktop/WORKBENCH.md`.
pub fn search_budget(crop_w: u32, crop_h: u32, search_w: u32, search_h: u32) -> SearchBudget {
    if crop_w == 0 || crop_h == 0 || search_w < crop_w || search_h < crop_h {
        return SearchBudget {
            placements: 0,
            compared_pixels: 0,
            search_too_small: true,
            placements_exceeded: false,
            pixels_exceeded: false,
        };
    }
    let placements_x = u64::from(search_w - crop_w) + 1;
    let placements_y = u64::from(search_h - crop_h) + 1;
    let placements = placements_x.saturating_mul(placements_y);
    let template_pixels = u64::from(crop_w).saturating_mul(u64::from(crop_h));
    let compared_pixels = placements.saturating_mul(template_pixels);
    SearchBudget {
        placements,
        compared_pixels,
        search_too_small: false,
        placements_exceeded: placements > MAX_PLACEMENTS,
        pixels_exceeded: compared_pixels > MAX_COMPARED_PIXELS,
    }
}

pub fn clamp_crop(rect: &mut PixelRect, frame_w: u32, frame_h: u32) {
    let fw = frame_w.max(1);
    let fh = frame_h.max(1);
    let min_w = MIN_TEMPLATE_SIDE.min(fw);
    let max_w = MAX_TEMPLATE_SIDE.min(fw).max(min_w);
    let min_h = MIN_TEMPLATE_SIDE.min(fh);
    let max_h = MAX_TEMPLATE_SIDE.min(fh).max(min_h);
    rect.width = rect.width.clamp(min_w, max_w);
    rect.height = rect.height.clamp(min_h, max_h);
    rect.x = rect.x.min(fw.saturating_sub(rect.width));
    rect.y = rect.y.min(fh.saturating_sub(rect.height));
}

pub fn clamp_search(rect: &mut PixelRect, frame_w: u32, frame_h: u32) {
    let fw = frame_w.max(1);
    let fh = frame_h.max(1);
    rect.width = rect.width.clamp(1, fw);
    rect.height = rect.height.clamp(1, fh);
    rect.x = rect.x.min(fw.saturating_sub(rect.width));
    rect.y = rect.y.min(fh.saturating_sub(rect.height));
}

pub fn clamp_click(click: &mut PixelPoint, template_w: u32, template_h: u32) {
    click.x = click.x.min(template_w.saturating_sub(1));
    click.y = click.y.min(template_h.saturating_sub(1));
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Corner {
    TopLeft,
    TopRight,
    BottomLeft,
    BottomRight,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum DragTarget {
    ClickPoint,
    CropCorner(Corner),
    CropMove,
    SearchCorner(Corner),
    SearchMove,
    Pan,
}

#[derive(Clone)]
struct ActiveDrag {
    target: DragTarget,
    start_px: Vec2,
    start_crop: PixelRect,
    start_search: PixelRect,
}

pub enum StudioMode {
    CreateNew {
        run_id: String,
        observation_id: String,
        epoch: u64,
    },
    EditExisting {
        sha256: String,
        scale: f64,
        template_width: u32,
        template_height: u32,
        template_png_base64: String,
        template_texture: Option<egui::TextureHandle>,
        template_decode_error: Option<String>,
        template_decoded: bool,
    },
}

pub enum StudioAction {
    None,
    Close,
    CreateAnchor {
        run_id: String,
        observation_id: String,
        epoch: u64,
        key: String,
        crop: PixelRect,
        search: PixelRect,
        click: PixelPoint,
    },
    SaveExisting {
        key: String,
        search: PixelRect,
        click: PixelPoint,
    },
}

pub struct AnchorStudio {
    pub mode: StudioMode,
    pub target_key: String,
    pub frame_width: u32,
    pub frame_height: u32,
    pub crop: PixelRect,
    pub search: PixelRect,
    pub click: PixelPoint,
    pub zoom: ZoomMode,
    pub pan: Vec2,
    drag: Option<ActiveDrag>,
}

impl AnchorStudio {
    #[allow(clippy::too_many_arguments)]
    pub fn create_new(
        run_id: String,
        observation_id: String,
        epoch: u64,
        frame_width: u32,
        frame_height: u32,
        target_key: String,
        mut crop: PixelRect,
        mut search: PixelRect,
        mut click: PixelPoint,
    ) -> Self {
        clamp_crop(&mut crop, frame_width, frame_height);
        clamp_search(&mut search, frame_width, frame_height);
        clamp_click(&mut click, crop.width, crop.height);
        Self {
            mode: StudioMode::CreateNew {
                run_id,
                observation_id,
                epoch,
            },
            target_key,
            frame_width: frame_width.max(1),
            frame_height: frame_height.max(1),
            crop,
            search,
            click,
            zoom: ZoomMode::Fit,
            pan: Vec2::ZERO,
            drag: None,
        }
    }

    pub fn edit_existing(key: String, anchor: &VisualAnchor) -> Self {
        let frame_width = anchor.frame_width.max(anchor.width).max(1);
        let frame_height = anchor.frame_height.max(anchor.height).max(1);
        let mut search = anchor.search.clone();
        clamp_search(&mut search, frame_width, frame_height);
        let mut click = anchor.click.clone();
        clamp_click(&mut click, anchor.width.max(1), anchor.height.max(1));
        let crop = PixelRect {
            x: search
                .x
                .saturating_add(search.width.saturating_sub(anchor.width) / 2)
                .min(frame_width.saturating_sub(anchor.width.max(1))),
            y: search
                .y
                .saturating_add(search.height.saturating_sub(anchor.height) / 2)
                .min(frame_height.saturating_sub(anchor.height.max(1))),
            width: anchor.width.max(1),
            height: anchor.height.max(1),
        };
        Self {
            mode: StudioMode::EditExisting {
                sha256: anchor.sha256.clone(),
                scale: anchor.scale,
                template_width: anchor.width.max(1),
                template_height: anchor.height.max(1),
                template_png_base64: anchor.png_base64.clone(),
                template_texture: None,
                template_decode_error: None,
                template_decoded: false,
            },
            target_key: key,
            frame_width,
            frame_height,
            crop,
            search,
            click,
            zoom: ZoomMode::Fit,
            pan: Vec2::ZERO,
            drag: None,
        }
    }

    pub fn template_size(&self) -> (u32, u32) {
        match &self.mode {
            StudioMode::CreateNew { .. } => (self.crop.width, self.crop.height),
            StudioMode::EditExisting {
                template_width,
                template_height,
                ..
            } => (*template_width, *template_height),
        }
    }

    pub fn budget(&self) -> SearchBudget {
        let (tw, th) = self.template_size();
        search_budget(tw, th, self.search.width, self.search.height)
    }

    fn ensure_template_texture(&mut self, ctx: &egui::Context) {
        if let StudioMode::EditExisting {
            template_width,
            template_height,
            template_png_base64,
            template_texture,
            template_decode_error,
            template_decoded,
            ..
        } = &mut self.mode
            && !*template_decoded
        {
            *template_decoded = true;
            match decode_template_png(template_png_base64, *template_width, *template_height) {
                Ok(image) => {
                    *template_texture = Some(ctx.load_texture(
                        format!("anchor-studio-template-{}", self.target_key),
                        image,
                        egui::TextureOptions::NEAREST,
                    ));
                }
                Err(error) => {
                    *template_decode_error = Some(error);
                }
            }
        }
    }

    pub fn ui(
        &mut self,
        ui: &mut egui::Ui,
        live_texture: Option<&(String, egui::TextureHandle)>,
        live_capture_valid: bool,
        editor_ready: bool,
        anchor_busy: bool,
    ) -> StudioAction {
        self.ensure_template_texture(ui.ctx());
        let mut action = StudioAction::None;
        let is_create = matches!(self.mode, StudioMode::CreateNew { .. });
        let budget = self.budget();

        // Header bar
        egui::Frame::new()
            .fill(Color32::from_rgb(248, 249, 255))
            .stroke(Stroke::new(1.0, Color32::from_rgb(195, 198, 215)))
            .inner_margin(egui::Margin::symmetric(12, 8))
            .corner_radius(CornerRadius::same(6))
            .show(ui, |ui| {
                ui.horizontal(|ui| {
                    ui.strong(format!("Visual Anchor Studio · {}", self.target_key));
                    ui.separator();
                    ui.small(if is_create {
                        "New anchor from live capture"
                    } else {
                        "Edit saved visual target"
                    });
                    ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                        if ui.button("Close studio").clicked() {
                            action = StudioAction::Close;
                        }
                        let save_label = if is_create {
                            "Create and insert visual anchor"
                        } else {
                            "Save anchor changes"
                        };
                        let can_save = if is_create {
                            live_capture_valid
                                && editor_ready
                                && !anchor_busy
                                && !self.target_key.trim().is_empty()
                                && self.target_key.len() <= 96
                                && budget.within_limits()
                        } else {
                            budget.within_limits()
                        };
                        let save_btn = egui::Button::new(
                            egui::RichText::new(save_label).color(Color32::WHITE),
                        )
                        .fill(Color32::from_rgb(37, 99, 235));
                        if ui.add_enabled(can_save, save_btn).clicked() {
                            action = match &self.mode {
                                StudioMode::CreateNew {
                                    run_id,
                                    observation_id,
                                    epoch,
                                } => StudioAction::CreateAnchor {
                                    run_id: run_id.clone(),
                                    observation_id: observation_id.clone(),
                                    epoch: *epoch,
                                    key: self.target_key.trim().to_owned(),
                                    crop: self.crop.clone(),
                                    search: self.search.clone(),
                                    click: self.click.clone(),
                                },
                                StudioMode::EditExisting { .. } => StudioAction::SaveExisting {
                                    key: self.target_key.clone(),
                                    search: self.search.clone(),
                                    click: self.click.clone(),
                                },
                            };
                        }
                        ui.separator();
                        if ui.button("Reset pan").clicked() {
                            self.pan = Vec2::ZERO;
                        }
                        for mode in [ZoomMode::X4, ZoomMode::X2, ZoomMode::X1, ZoomMode::Fit] {
                            let selected = self.zoom == mode;
                            if ui.selectable_label(selected, mode.label()).clicked() {
                                self.zoom = mode;
                            }
                        }
                    });
                });
            });

        if is_create && !live_capture_valid {
            ui.colored_label(
                Color32::from_rgb(186, 26, 26),
                "The source run or capture is no longer active. Close the studio or refresh the capture before creating an anchor.",
            );
        }

        ui.add_space(6.0);

        // Main split: left zoomable canvas + right inspector rail
        let total_avail = ui.available_size();
        let inspector_width = 285.0_f32.min((total_avail.x * 0.38).max(220.0));
        let canvas_width = (total_avail.x - inspector_width - 12.0).max(240.0);
        let content_height = total_avail.y.max(360.0);

        ui.horizontal_top(|ui| {
            // Left: interactive canvas
            ui.allocate_ui_with_layout(
                Vec2::new(canvas_width, content_height),
                egui::Layout::top_down(egui::Align::LEFT),
                |ui| {
                    self.canvas_ui(ui, live_texture, content_height);
                },
            );

            ui.add_space(6.0);

            // Right: inspector rail
            ui.allocate_ui_with_layout(
                Vec2::new(inspector_width, content_height),
                egui::Layout::top_down(egui::Align::LEFT),
                |ui| {
                    egui::ScrollArea::vertical()
                        .id_salt("anchor-studio-inspector")
                        .show(ui, |ui| {
                            self.inspector_ui(ui, live_texture, editor_ready);
                        });
                },
            );
        });

        action
    }

    fn canvas_ui(
        &mut self,
        ui: &mut egui::Ui,
        live_texture: Option<&(String, egui::TextureHandle)>,
        height: f32,
    ) {
        let canvas_height = (height - 26.0).max(240.0);
        let desired = Vec2::new(ui.available_width().max(200.0), canvas_height);
        let (rect, response) = ui.allocate_exact_size(desired, Sense::click_and_drag());
        let painter = ui.painter_at(rect);

        // Checkerboard background
        draw_checkerboard(&painter, rect);

        let fw = self.frame_width as f32;
        let fh = self.frame_height as f32;
        let scale = match self.zoom {
            ZoomMode::Fit => ((rect.width() - 32.0) / fw)
                .min((rect.height() - 32.0) / fh)
                .clamp(0.1, 4.0),
            ZoomMode::X1 => 1.0,
            ZoomMode::X2 => 2.0,
            ZoomMode::X4 => 4.0,
        };
        let frame_size = Vec2::new(fw * scale, fh * scale);
        let origin = rect.center() + self.pan - frame_size * 0.5;
        let frame_rect = Rect::from_min_size(origin, frame_size);

        let px_to_screen = |x: f32, y: f32| origin + Vec2::new(x * scale, y * scale);
        let screen_to_px = |pos: Pos2| (pos - origin) / scale;

        // Frame backdrop / image
        painter.rect_filled(frame_rect, 2.0, Color32::WHITE);
        match &self.mode {
            StudioMode::CreateNew { observation_id, .. } => {
                if let Some((id, texture)) = live_texture
                    && id == observation_id
                {
                    painter.image(
                        texture.id(),
                        frame_rect,
                        Rect::from_min_max(Pos2::ZERO, Pos2::new(1.0, 1.0)),
                        Color32::WHITE,
                    );
                } else {
                    painter.text(
                        frame_rect.center(),
                        egui::Align2::CENTER_CENTER,
                        "No decoded capture texture available",
                        egui::FontId::proportional(13.0),
                        Color32::from_rgb(90, 95, 110),
                    );
                }
            }
            StudioMode::EditExisting {
                template_texture,
                template_width,
                template_height,
                ..
            } => {
                // Keep preview placement synced inside search region
                let tx = self
                    .search
                    .x
                    .saturating_add(self.search.width.saturating_sub(*template_width) / 2)
                    .min(self.frame_width.saturating_sub(*template_width));
                let ty = self
                    .search
                    .y
                    .saturating_add(self.search.height.saturating_sub(*template_height) / 2)
                    .min(self.frame_height.saturating_sub(*template_height));
                self.crop = PixelRect {
                    x: tx,
                    y: ty,
                    width: *template_width,
                    height: *template_height,
                };
                // Subtle frame grid
                painter.rect_filled(frame_rect, 2.0, Color32::from_rgb(245, 247, 252));
                if let Some(tex) = template_texture {
                    let tmpl_rect = Rect::from_min_max(
                        px_to_screen(self.crop.x as f32, self.crop.y as f32),
                        px_to_screen(
                            (self.crop.x + self.crop.width) as f32,
                            (self.crop.y + self.crop.height) as f32,
                        ),
                    );
                    painter.image(
                        tex.id(),
                        tmpl_rect,
                        Rect::from_min_max(Pos2::ZERO, Pos2::new(1.0, 1.0)),
                        Color32::WHITE,
                    );
                }
            }
        }
        painter.rect_stroke(
            frame_rect,
            2.0,
            Stroke::new(1.0, Color32::from_rgb(160, 166, 184)),
            egui::StrokeKind::Outside,
        );

        // Compute overlay screen rects
        let search_rect = Rect::from_min_max(
            px_to_screen(self.search.x as f32, self.search.y as f32),
            px_to_screen(
                (self.search.x + self.search.width) as f32,
                (self.search.y + self.search.height) as f32,
            ),
        );
        let crop_rect = Rect::from_min_max(
            px_to_screen(self.crop.x as f32, self.crop.y as f32),
            px_to_screen(
                (self.crop.x + self.crop.width) as f32,
                (self.crop.y + self.crop.height) as f32,
            ),
        );
        let click_pos = px_to_screen(
            (self.crop.x + self.click.x) as f32 + 0.5,
            (self.crop.y + self.click.y) as f32 + 0.5,
        );

        // Handle pointer dragging
        let is_create = matches!(self.mode, StudioMode::CreateNew { .. });
        if response.drag_started()
            && let Some(pos) = response.interact_pointer_pos()
        {
            let target = hit_test(pos, click_pos, crop_rect, search_rect, is_create);
            self.drag = Some(ActiveDrag {
                target,
                start_px: screen_to_px(pos),
                start_crop: self.crop.clone(),
                start_search: self.search.clone(),
            });
        }
        if response.dragged()
            && let Some(drag) = self.drag.clone()
        {
            if drag.target == DragTarget::Pan {
                self.pan += response.drag_delta();
            } else if let Some(pos) = response.interact_pointer_pos() {
                let cur_px = screen_to_px(pos);
                let delta = cur_px - drag.start_px;
                self.apply_drag(&drag, cur_px, delta);
            }
        }
        if response.drag_stopped() {
            self.drag = None;
        }

        // Recompute overlay rects after drag for immediate visual feedback
        let search_rect = Rect::from_min_max(
            px_to_screen(self.search.x as f32, self.search.y as f32),
            px_to_screen(
                (self.search.x + self.search.width) as f32,
                (self.search.y + self.search.height) as f32,
            ),
        );
        let crop_rect = Rect::from_min_max(
            px_to_screen(self.crop.x as f32, self.crop.y as f32),
            px_to_screen(
                (self.crop.x + self.crop.width) as f32,
                (self.crop.y + self.crop.height) as f32,
            ),
        );
        let click_pos = px_to_screen(
            (self.crop.x + self.click.x) as f32 + 0.5,
            (self.crop.y + self.click.y) as f32 + 0.5,
        );

        // Draw search region (dashed indigo)
        let indigo = Color32::from_rgb(37, 99, 235);
        painter.rect_filled(
            search_rect,
            0.0,
            Color32::from_rgba_unmultiplied(37, 99, 235, 18),
        );
        draw_dashed_rect(&painter, search_rect, Stroke::new(1.5, indigo), 6.0, 4.0);
        draw_corner_handles(&painter, search_rect, indigo, 4.0);
        painter.text(
            Pos2::new(
                search_rect.left() + 2.0,
                (search_rect.top() - 14.0).max(rect.top() + 2.0),
            ),
            egui::Align2::LEFT_TOP,
            format!(
                "Search region ({}×{})",
                self.search.width, self.search.height
            ),
            egui::FontId::proportional(11.0),
            Color32::from_rgb(0, 74, 198),
        );

        // Draw template crop box (solid blue)
        painter.rect_filled(
            crop_rect,
            0.0,
            Color32::from_rgba_unmultiplied(37, 99, 235, 28),
        );
        painter.rect_stroke(
            crop_rect,
            0.0,
            Stroke::new(2.0, indigo),
            egui::StrokeKind::Outside,
        );
        if is_create {
            draw_corner_handles(&painter, crop_rect, indigo, 4.5);
        }

        // Draw click crosshair
        draw_crosshair(&painter, click_pos, 10.0, indigo);

        // Canvas border
        painter.rect_stroke(
            rect,
            4.0,
            Stroke::new(1.0, Color32::from_rgb(195, 198, 215)),
            egui::StrokeKind::Inside,
        );

        // Footer pixel readout
        ui.horizontal(|ui| {
            ui.small(format!(
                "Frame {}×{} px · Zoom {}",
                self.frame_width,
                self.frame_height,
                self.zoom.label()
            ));
            if let Some(hover) = response.hover_pos() {
                let px = screen_to_px(hover);
                let cx = px.x.floor().clamp(0.0, (self.frame_width - 1) as f32) as u32;
                let cy = px.y.floor().clamp(0.0, (self.frame_height - 1) as f32) as u32;
                ui.separator();
                ui.small(format!("Cursor ({cx}, {cy})"));
            }
            ui.separator();
            ui.small("Drag handles to resize/move · Drag background to pan");
        });
    }

    fn apply_drag(&mut self, drag: &ActiveDrag, cur_px: Vec2, delta: Vec2) {
        let dx = delta.x.round() as i64;
        let dy = delta.y.round() as i64;
        match drag.target {
            DragTarget::Pan => {}
            DragTarget::ClickPoint => {
                let rel_x = (cur_px.x - self.crop.x as f32).floor().max(0.0) as u32;
                let rel_y = (cur_px.y - self.crop.y as f32).floor().max(0.0) as u32;
                let (tw, th) = self.template_size();
                self.click.x = rel_x;
                self.click.y = rel_y;
                clamp_click(&mut self.click, tw, th);
            }
            DragTarget::CropMove => {
                let max_x = self.frame_width.saturating_sub(self.crop.width);
                let max_y = self.frame_height.saturating_sub(self.crop.height);
                self.crop.x = (i64::from(drag.start_crop.x) + dx).clamp(0, i64::from(max_x)) as u32;
                self.crop.y = (i64::from(drag.start_crop.y) + dy).clamp(0, i64::from(max_y)) as u32;
            }
            DragTarget::CropCorner(corner) => {
                self.crop = resize_rect(
                    &drag.start_crop,
                    corner,
                    dx,
                    dy,
                    MIN_TEMPLATE_SIDE.min(self.frame_width),
                    MAX_TEMPLATE_SIDE.min(self.frame_width),
                    MIN_TEMPLATE_SIDE.min(self.frame_height),
                    MAX_TEMPLATE_SIDE.min(self.frame_height),
                    self.frame_width,
                    self.frame_height,
                );
                clamp_crop(&mut self.crop, self.frame_width, self.frame_height);
                clamp_click(&mut self.click, self.crop.width, self.crop.height);
            }
            DragTarget::SearchMove => {
                let max_x = self.frame_width.saturating_sub(self.search.width);
                let max_y = self.frame_height.saturating_sub(self.search.height);
                self.search.x =
                    (i64::from(drag.start_search.x) + dx).clamp(0, i64::from(max_x)) as u32;
                self.search.y =
                    (i64::from(drag.start_search.y) + dy).clamp(0, i64::from(max_y)) as u32;
            }
            DragTarget::SearchCorner(corner) => {
                self.search = resize_rect(
                    &drag.start_search,
                    corner,
                    dx,
                    dy,
                    1,
                    self.frame_width,
                    1,
                    self.frame_height,
                    self.frame_width,
                    self.frame_height,
                );
                clamp_search(&mut self.search, self.frame_width, self.frame_height);
            }
        }
    }

    fn inspector_ui(
        &mut self,
        ui: &mut egui::Ui,
        live_texture: Option<&(String, egui::TextureHandle)>,
        editor_ready: bool,
    ) {
        let (tw, th) = self.template_size();
        let budget = self.budget();

        // 1. 2x Magnified Template Preview (Pixel Loupe)
        ui.group(|ui| {
            ui.strong("2x Template preview");
            ui.small(format!("{tw}×{th} px (bounds 8–128 px per side)"));
            let max_preview = Vec2::new(240.0, 140.0);
            let preview_size = Vec2::new(
                (tw as f32 * 2.0).min(max_preview.x),
                (th as f32 * 2.0).min(max_preview.y),
            )
            .max(Vec2::new(16.0, 16.0));

            let (preview_rect, _) = ui.allocate_exact_size(preview_size, Sense::hover());
            let painter = ui.painter_at(preview_rect);
            draw_checkerboard(&painter, preview_rect);

            match &self.mode {
                StudioMode::CreateNew { observation_id, .. } => {
                    if let Some((id, texture)) = live_texture
                        && id == observation_id
                    {
                        let fw = self.frame_width as f32;
                        let fh = self.frame_height as f32;
                        let uv = Rect::from_min_max(
                            Pos2::new(self.crop.x as f32 / fw, self.crop.y as f32 / fh),
                            Pos2::new(
                                (self.crop.x + self.crop.width) as f32 / fw,
                                (self.crop.y + self.crop.height) as f32 / fh,
                            ),
                        );
                        painter.image(texture.id(), preview_rect, uv, Color32::WHITE);
                    } else {
                        painter.text(
                            preview_rect.center(),
                            egui::Align2::CENTER_CENTER,
                            "No capture",
                            egui::FontId::proportional(11.0),
                            Color32::GRAY,
                        );
                    }
                }
                StudioMode::EditExisting {
                    template_texture,
                    template_decode_error,
                    ..
                } => {
                    if let Some(tex) = template_texture {
                        painter.image(
                            tex.id(),
                            preview_rect,
                            Rect::from_min_max(Pos2::ZERO, Pos2::new(1.0, 1.0)),
                            Color32::WHITE,
                        );
                    } else {
                        painter.text(
                            preview_rect.center(),
                            egui::Align2::CENTER_CENTER,
                            template_decode_error
                                .as_deref()
                                .unwrap_or("Template preview unavailable"),
                            egui::FontId::proportional(11.0),
                            Color32::GRAY,
                        );
                    }
                }
            }

            // Crosshair overlay on 2x preview
            let cx = preview_rect.left()
                + ((self.click.x as f32 + 0.5) / tw.max(1) as f32) * preview_rect.width();
            let cy = preview_rect.top()
                + ((self.click.y as f32 + 0.5) / th.max(1) as f32) * preview_rect.height();
            draw_crosshair(
                &painter,
                Pos2::new(cx, cy),
                7.0,
                Color32::from_rgb(37, 99, 235),
            );
            painter.rect_stroke(
                preview_rect,
                2.0,
                Stroke::new(1.0, Color32::from_rgb(195, 198, 215)),
                egui::StrokeKind::Inside,
            );
        });

        ui.add_space(6.0);

        // 2. Live Search Budget Meter
        ui.group(|ui| {
            ui.strong("Search budget");
            let placement_ratio =
                (budget.placements as f32 / MAX_PLACEMENTS as f32).clamp(0.0, 1.0);
            let pixel_ratio =
                (budget.compared_pixels as f32 / MAX_COMPARED_PIXELS as f32).clamp(0.0, 1.0);

            ui.small(format!(
                "Placements: {} / 1,000,000",
                format_u64(budget.placements)
            ));
            ui.add(
                egui::ProgressBar::new(placement_ratio)
                    .fill(budget_color(budget.placements_exceeded, placement_ratio)),
            );

            ui.small(format!(
                "Compared pixels: {} / 64,000,000",
                format_u64(budget.compared_pixels)
            ));
            ui.add(
                egui::ProgressBar::new(pixel_ratio)
                    .fill(budget_color(budget.pixels_exceeded, pixel_ratio)),
            );

            if budget.search_too_small {
                ui.colored_label(
                    Color32::from_rgb(186, 26, 26),
                    "Search region must be at least as large as the template crop.",
                );
            } else if !budget.within_limits() {
                ui.colored_label(
                    Color32::from_rgb(186, 26, 26),
                    "Search budget exceeds backend limits; narrow the search region.",
                );
            }
        });

        ui.add_space(6.0);

        // 3. Target Key & Synchronized Numeric Controls
        ui.group(|ui| {
            ui.strong("Target & coordinates");
            match &self.mode {
                StudioMode::CreateNew { .. } => {
                    let label = ui.label("Target key");
                    ui.add(
                        egui::TextEdit::singleline(&mut self.target_key)
                            .id_salt("studio-target-key")
                            .char_limit(96)
                            .desired_width(f32::INFINITY),
                    )
                    .labelled_by(label.id);
                    if !editor_ready {
                        ui.colored_label(
                            Color32::from_rgb(130, 69, 0),
                            "Load or compile a capability in Editor before inserting this target.",
                        );
                    }
                }
                StudioMode::EditExisting { sha256, scale, .. } => {
                    ui.label(format!("Target key: {}", self.target_key));
                    ui.small(format!(
                        "Pinned template {}… · scale {scale}",
                        &sha256[..sha256.len().min(12)]
                    ));
                }
            }

            ui.separator();

            if matches!(self.mode, StudioMode::CreateNew { .. }) {
                ui.label("Template crop (8–128 px)");
                let fw = self.frame_width;
                let fh = self.frame_height;
                let min_w = MIN_TEMPLATE_SIDE.min(fw);
                let max_w = MAX_TEMPLATE_SIDE.min(fw).max(min_w);
                let min_h = MIN_TEMPLATE_SIDE.min(fh);
                let max_h = MAX_TEMPLATE_SIDE.min(fh).max(min_h);
                egui::Grid::new("studio-crop-grid")
                    .num_columns(4)
                    .spacing([6.0, 4.0])
                    .show(ui, |ui| {
                        drag_u32(ui, "Crop X", &mut self.crop.x, 0..=fw.saturating_sub(1));
                        drag_u32(ui, "Crop Y", &mut self.crop.y, 0..=fh.saturating_sub(1));
                        ui.end_row();
                        drag_u32(ui, "Crop W", &mut self.crop.width, min_w..=max_w);
                        drag_u32(ui, "Crop H", &mut self.crop.height, min_h..=max_h);
                        ui.end_row();
                    });
                clamp_crop(&mut self.crop, fw, fh);
                clamp_click(&mut self.click, self.crop.width, self.crop.height);
                if ui.button("Fit search around crop (+32 px)").clicked() {
                    let pad = 32;
                    self.search.x = self.crop.x.saturating_sub(pad);
                    self.search.y = self.crop.y.saturating_sub(pad);
                    let right = self
                        .crop
                        .x
                        .saturating_add(self.crop.width)
                        .saturating_add(pad)
                        .min(fw);
                    let bottom = self
                        .crop
                        .y
                        .saturating_add(self.crop.height)
                        .saturating_add(pad)
                        .min(fh);
                    self.search.width = right.saturating_sub(self.search.x).max(self.crop.width);
                    self.search.height = bottom.saturating_sub(self.search.y).max(self.crop.height);
                    clamp_search(&mut self.search, fw, fh);
                }
                ui.separator();
            }

            ui.label("Search region (frame px)");
            let fw = self.frame_width;
            let fh = self.frame_height;
            egui::Grid::new("studio-search-grid")
                .num_columns(4)
                .spacing([6.0, 4.0])
                .show(ui, |ui| {
                    drag_u32(ui, "Search X", &mut self.search.x, 0..=fw.saturating_sub(1));
                    drag_u32(ui, "Search Y", &mut self.search.y, 0..=fh.saturating_sub(1));
                    ui.end_row();
                    drag_u32(ui, "Search W", &mut self.search.width, 1..=fw);
                    drag_u32(ui, "Search H", &mut self.search.height, 1..=fh);
                    ui.end_row();
                });
            clamp_search(&mut self.search, fw, fh);

            ui.separator();

            ui.label("Click point inside template");
            let (tw, th) = self.template_size();
            egui::Grid::new("studio-click-grid")
                .num_columns(4)
                .spacing([6.0, 4.0])
                .show(ui, |ui| {
                    drag_u32(ui, "Click X", &mut self.click.x, 0..=tw.saturating_sub(1));
                    drag_u32(ui, "Click Y", &mut self.click.y, 0..=th.saturating_sub(1));
                    ui.end_row();
                });
            clamp_click(&mut self.click, tw, th);
        });

        ui.add_space(4.0);
        ui.small("Visual targets support approved clicks only. Backend enforces sensitive-region rejection and exact RGBA matching.");
    }
}

fn drag_u32(ui: &mut egui::Ui, label: &str, value: &mut u32, range: std::ops::RangeInclusive<u32>) {
    let lbl = ui.label(label);
    ui.add(egui::DragValue::new(value).range(range))
        .labelled_by(lbl.id);
}

fn budget_color(exceeded: bool, ratio: f32) -> Color32 {
    if exceeded {
        Color32::from_rgb(186, 26, 26)
    } else if ratio > 0.75 {
        Color32::from_rgb(166, 89, 0)
    } else {
        Color32::from_rgb(37, 99, 235)
    }
}

fn format_u64(n: u64) -> String {
    let s = n.to_string();
    let mut out = String::with_capacity(s.len() + s.len() / 3);
    for (i, ch) in s.chars().enumerate() {
        if i > 0 && (s.len() - i).is_multiple_of(3) {
            out.push(',');
        }
        out.push(ch);
    }
    out
}

fn hit_test(
    pos: Pos2,
    click_pos: Pos2,
    crop_rect: Rect,
    search_rect: Rect,
    is_create: bool,
) -> DragTarget {
    if pos.distance(click_pos) <= 10.0 {
        return DragTarget::ClickPoint;
    }
    if is_create && let Some(corner) = hit_corner(pos, crop_rect, 9.0) {
        return DragTarget::CropCorner(corner);
    }
    if let Some(corner) = hit_corner(pos, search_rect, 9.0) {
        return DragTarget::SearchCorner(corner);
    }
    if is_create && crop_rect.contains(pos) {
        return DragTarget::CropMove;
    }
    if search_rect.contains(pos) {
        return DragTarget::SearchMove;
    }
    DragTarget::Pan
}

fn hit_corner(pos: Pos2, rect: Rect, radius: f32) -> Option<Corner> {
    for (corner, pt) in [
        (Corner::TopLeft, rect.left_top()),
        (Corner::TopRight, rect.right_top()),
        (Corner::BottomLeft, rect.left_bottom()),
        (Corner::BottomRight, rect.right_bottom()),
    ] {
        if pos.distance(pt) <= radius {
            return Some(corner);
        }
    }
    None
}

#[allow(clippy::too_many_arguments)]
fn resize_rect(
    start: &PixelRect,
    corner: Corner,
    dx: i64,
    dy: i64,
    min_w: u32,
    max_w: u32,
    min_h: u32,
    max_h: u32,
    frame_w: u32,
    frame_h: u32,
) -> PixelRect {
    let mut left = i64::from(start.x);
    let mut top = i64::from(start.y);
    let mut right = i64::from(start.x) + i64::from(start.width);
    let mut bottom = i64::from(start.y) + i64::from(start.height);

    match corner {
        Corner::TopLeft => {
            left = (left + dx).clamp(0, right - i64::from(min_w));
            left = left.max(right - i64::from(max_w));
            top = (top + dy).clamp(0, bottom - i64::from(min_h));
            top = top.max(bottom - i64::from(max_h));
        }
        Corner::TopRight => {
            right = (right + dx).clamp(left + i64::from(min_w), i64::from(frame_w));
            right = right.min(left + i64::from(max_w));
            top = (top + dy).clamp(0, bottom - i64::from(min_h));
            top = top.max(bottom - i64::from(max_h));
        }
        Corner::BottomLeft => {
            left = (left + dx).clamp(0, right - i64::from(min_w));
            left = left.max(right - i64::from(max_w));
            bottom = (bottom + dy).clamp(top + i64::from(min_h), i64::from(frame_h));
            bottom = bottom.min(top + i64::from(max_h));
        }
        Corner::BottomRight => {
            right = (right + dx).clamp(left + i64::from(min_w), i64::from(frame_w));
            right = right.min(left + i64::from(max_w));
            bottom = (bottom + dy).clamp(top + i64::from(min_h), i64::from(frame_h));
            bottom = bottom.min(top + i64::from(max_h));
        }
    }

    PixelRect {
        x: left.max(0) as u32,
        y: top.max(0) as u32,
        width: (right - left).max(1) as u32,
        height: (bottom - top).max(1) as u32,
    }
}

fn draw_checkerboard(painter: &egui::Painter, rect: Rect) {
    painter.rect_filled(rect, 0.0, Color32::from_rgb(244, 246, 250));
    let cell = 12.0;
    let alt = Color32::from_rgb(233, 236, 242);
    let cols = (rect.width() / cell).ceil() as usize;
    let rows = (rect.height() / cell).ceil() as usize;
    // Cap tile count so large viewports stay lightweight
    if cols.saturating_mul(rows) > 8000 {
        return;
    }
    for row in 0..rows {
        for col in 0..cols {
            if (row + col) % 2 == 1 {
                let min = rect.min + Vec2::new(col as f32 * cell, row as f32 * cell);
                let max = Pos2::new(
                    (min.x + cell).min(rect.right()),
                    (min.y + cell).min(rect.bottom()),
                );
                painter.rect_filled(Rect::from_min_max(min, max), 0.0, alt);
            }
        }
    }
}

fn draw_dashed_rect(painter: &egui::Painter, rect: Rect, stroke: Stroke, dash: f32, gap: f32) {
    let edges = [
        (rect.left_top(), rect.right_top()),
        (rect.right_top(), rect.right_bottom()),
        (rect.right_bottom(), rect.left_bottom()),
        (rect.left_bottom(), rect.left_top()),
    ];
    for (start, end) in edges {
        let vec = end - start;
        let len = vec.length();
        if len <= 0.5 {
            continue;
        }
        let dir = vec / len;
        let mut t = 0.0;
        while t < len {
            let seg_end = (t + dash).min(len);
            painter.line_segment([start + dir * t, start + dir * seg_end], stroke);
            t += dash + gap;
        }
    }
}

fn draw_corner_handles(painter: &egui::Painter, rect: Rect, color: Color32, half: f32) {
    for pt in [
        rect.left_top(),
        rect.right_top(),
        rect.left_bottom(),
        rect.right_bottom(),
    ] {
        let handle = Rect::from_center_size(pt, Vec2::splat(half * 2.0));
        painter.rect_filled(handle, 1.0, Color32::WHITE);
        painter.rect_stroke(
            handle,
            1.0,
            Stroke::new(1.5, color),
            egui::StrokeKind::Inside,
        );
    }
}

fn draw_crosshair(painter: &egui::Painter, center: Pos2, radius: f32, color: Color32) {
    painter.line_segment(
        [
            Pos2::new(center.x - radius, center.y),
            Pos2::new(center.x + radius, center.y),
        ],
        Stroke::new(2.0, Color32::WHITE),
    );
    painter.line_segment(
        [
            Pos2::new(center.x, center.y - radius),
            Pos2::new(center.x, center.y + radius),
        ],
        Stroke::new(2.0, Color32::WHITE),
    );
    painter.line_segment(
        [
            Pos2::new(center.x - radius, center.y),
            Pos2::new(center.x + radius, center.y),
        ],
        Stroke::new(1.0, color),
    );
    painter.line_segment(
        [
            Pos2::new(center.x, center.y - radius),
            Pos2::new(center.x, center.y + radius),
        ],
        Stroke::new(1.0, color),
    );
    painter.circle_filled(center, 3.5, color);
    painter.circle_stroke(center, 3.5, Stroke::new(1.0, Color32::WHITE));
}

pub fn decode_template_png(
    png_base64: &str,
    expected_w: u32,
    expected_h: u32,
) -> Result<ColorImage, String> {
    if png_base64.is_empty()
        || png_base64.len() > MAX_ANCHOR_BASE64_BYTES
        || expected_w == 0
        || expected_h == 0
        || expected_w > MAX_TEMPLATE_SIDE
        || expected_h > MAX_TEMPLATE_SIDE
    {
        return Err("Template PNG is missing or exceeds visual anchor bounds.".into());
    }
    let bytes = STANDARD
        .decode(png_base64)
        .map_err(|_| "Template base64 is invalid.")?;
    if bytes.len() > MAX_ANCHOR_PNG_BYTES {
        return Err("Template PNG exceeds 96 KiB limit.".into());
    }
    let mut reader = image::ImageReader::with_format(Cursor::new(&bytes), image::ImageFormat::Png);
    let mut limits = image::Limits::default();
    limits.max_image_width = Some(expected_w);
    limits.max_image_height = Some(expected_h);
    limits.max_alloc = Some(4 * 1024 * 1024);
    reader.limits(limits);
    let decoded = reader
        .decode()
        .map_err(|_| "Template PNG decode failed or exceeded bounds.")?;
    if decoded.width() != expected_w || decoded.height() != expected_h {
        return Err("Template PNG dimensions disagree.".into());
    }
    let pixels = decoded.into_rgba8();
    Ok(ColorImage::from_rgba_unmultiplied(
        [expected_w as usize, expected_h as usize],
        pixels.as_raw(),
    ))
}

#[cfg(test)]
mod tests {
    use super::{
        MAX_COMPARED_PIXELS, MAX_PLACEMENTS, clamp_click, clamp_crop, clamp_search,
        decode_template_png, format_u64, search_budget,
    };
    use crate::editor::{PixelPoint, PixelRect};
    use base64::{Engine, engine::general_purpose::STANDARD};
    use std::io::Cursor;

    #[test]
    fn search_budget_reports_exact_placements_and_compared_pixels() {
        let budget = search_budget(32, 32, 220, 64);
        assert!(!budget.search_too_small);
        assert_eq!(budget.placements, (220 - 32 + 1) * (64 - 32 + 1));
        assert_eq!(budget.compared_pixels, budget.placements * 32 * 32);
        assert!(budget.within_limits());

        let too_small = search_budget(32, 32, 16, 64);
        assert!(too_small.search_too_small);
        assert!(!too_small.within_limits());

        let over_pixels = search_budget(128, 128, 256, 256);
        assert_eq!(over_pixels.placements, 129 * 129);
        assert!(over_pixels.compared_pixels > MAX_COMPARED_PIXELS);
        assert!(over_pixels.pixels_exceeded);
        assert!(!over_pixels.within_limits());

        let over_placements = search_budget(8, 8, 1020, 1020);
        assert!(over_placements.placements > MAX_PLACEMENTS);
        assert!(over_placements.placements_exceeded);
        assert!(!over_placements.within_limits());
    }

    #[test]
    fn clamping_enforces_visual_anchor_bounds() {
        let mut crop = PixelRect {
            x: 300,
            y: 300,
            width: 200,
            height: 2,
        };
        clamp_crop(&mut crop, 320, 240);
        assert_eq!(crop.width, 128);
        assert_eq!(crop.height, 8);
        assert!(crop.x + crop.width <= 320);
        assert!(crop.y + crop.height <= 240);

        let mut search = PixelRect {
            x: 400,
            y: 400,
            width: 0,
            height: 999,
        };
        clamp_search(&mut search, 320, 240);
        assert_eq!(search.width, 1);
        assert_eq!(search.height, 240);
        assert!(search.x + search.width <= 320);
        assert!(search.y + search.height <= 240);

        let mut click = PixelPoint { x: 99, y: 99 };
        clamp_click(&mut click, 32, 16);
        assert_eq!(click.x, 31);
        assert_eq!(click.y, 15);
    }

    #[test]
    fn template_png_decoder_validates_dimensions_and_rejects_bad_data() {
        let mut encoded = Cursor::new(Vec::new());
        image::DynamicImage::new_rgba8(8, 8)
            .write_to(&mut encoded, image::ImageFormat::Png)
            .unwrap();
        let b64 = STANDARD.encode(encoded.into_inner());
        let img = decode_template_png(&b64, 8, 8).unwrap();
        assert_eq!(img.resolution(), [8, 8]);
        assert!(decode_template_png(&b64, 16, 8).is_err());
        assert!(decode_template_png("not-valid-base64", 8, 8).is_err());
        assert_eq!(format_u64(18400), "18,400");
        assert_eq!(format_u64(1_000_000), "1,000,000");
    }
}
