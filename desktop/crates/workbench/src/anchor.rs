//! Interactive visual anchor canvas overlay, coordinate mapping, search-budget
//! validation, and cached decoded template previews for the structured editor.
use crate::editor::{PixelPoint, PixelRect, VisualAnchor};
use base64::{Engine, engine::general_purpose::STANDARD};
use eframe::egui::{self, Color32, ColorImage, Pos2, Rect, Sense, Stroke, StrokeKind, Vec2};
use std::collections::hash_map::DefaultHasher;
use std::hash::{Hash, Hasher};
use std::io::Cursor;

pub const MIN_TEMPLATE_SIDE: u32 = 8;
pub const MAX_TEMPLATE_SIDE: u32 = 128;
pub const MAX_SEARCH_PLACEMENTS: u64 = 1_000_000;
pub const MAX_COMPARED_PIXELS: u64 = 64_000_000;
const MAX_ANCHOR_BASE64_BYTES: usize = 256 * 1024;

const SEARCH_COLOR: Color32 = Color32::from_rgb(0, 74, 198);
const SEARCH_FILL: Color32 = Color32::from_rgba_premultiplied(0, 12, 32, 16);
const CROP_COLOR: Color32 = Color32::from_rgb(37, 99, 235);
const CROP_FILL: Color32 = Color32::from_rgba_premultiplied(6, 16, 38, 28);
const HANDLE_FILL: Color32 = Color32::WHITE;
const WARN_COLOR: Color32 = Color32::from_rgb(180, 40, 35);
const SURFACE_LOW: Color32 = Color32::from_rgb(242, 243, 249);
const OUTLINE_VARIANT: Color32 = Color32::from_rgb(195, 198, 215);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AnchorTool {
    TemplateCrop,
    SearchRegion,
    ClickPoint,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SearchBudget {
    pub placements: u64,
    pub compared_pixels: u64,
    pub exceeds_placements: bool,
    pub exceeds_pixels: bool,
    pub smaller_than_crop: bool,
}

pub fn search_budget(crop_w: u32, crop_h: u32, search: &PixelRect) -> SearchBudget {
    if crop_w == 0 || crop_h == 0 || search.width < crop_w || search.height < crop_h {
        return SearchBudget {
            placements: 0,
            compared_pixels: 0,
            exceeds_placements: false,
            exceeds_pixels: false,
            smaller_than_crop: crop_w > 0 && crop_h > 0,
        };
    }
    let dx = u64::from(search.width - crop_w) + 1;
    let dy = u64::from(search.height - crop_h) + 1;
    let placements = dx.saturating_mul(dy);
    let template_pixels = u64::from(crop_w).saturating_mul(u64::from(crop_h));
    let compared_pixels = placements.saturating_mul(template_pixels);
    SearchBudget {
        placements,
        compared_pixels,
        exceeds_placements: placements > MAX_SEARCH_PLACEMENTS,
        exceeds_pixels: compared_pixels > MAX_COMPARED_PIXELS,
        smaller_than_crop: false,
    }
}

pub fn search_budget_warning(crop_w: u32, crop_h: u32, search: &PixelRect) -> Option<String> {
    let budget = search_budget(crop_w, crop_h, search);
    if budget.smaller_than_crop {
        return Some(format!(
            "Search region ({}×{}) is smaller than the template crop ({crop_w}×{crop_h}).",
            search.width, search.height
        ));
    }
    if budget.exceeds_placements || budget.exceeds_pixels {
        return Some(format!(
            "Search region exceeds matching limits ({} placements, {} compared pixels; limit is 1,000,000 placements and 64,000,000 compared pixels).",
            budget.placements, budget.compared_pixels
        ));
    }
    None
}

pub fn crop_bounds_warning(crop: &PixelRect) -> Option<String> {
    if crop.width < MIN_TEMPLATE_SIDE
        || crop.width > MAX_TEMPLATE_SIDE
        || crop.height < MIN_TEMPLATE_SIDE
        || crop.height > MAX_TEMPLATE_SIDE
    {
        return Some(format!(
            "Template crop must be {MIN_TEMPLATE_SIDE}–{MAX_TEMPLATE_SIDE} pixels per side (currently {}×{}).",
            crop.width, crop.height
        ));
    }
    None
}

pub fn screen_to_pixel(pos: Pos2, rect: Rect, img_w: u32, img_h: u32) -> PixelPoint {
    let w = rect.width().max(1.0);
    let h = rect.height().max(1.0);
    let nx = ((pos.x - rect.min.x) / w).clamp(0.0, 1.0);
    let ny = ((pos.y - rect.min.y) / h).clamp(0.0, 1.0);
    let max_x = img_w.saturating_sub(1);
    let max_y = img_h.saturating_sub(1);
    let x = (nx * img_w as f32).floor() as u32;
    let y = (ny * img_h as f32).floor() as u32;
    PixelPoint {
        x: x.min(max_x),
        y: y.min(max_y),
    }
}

pub fn pixel_to_screen(pt: PixelPoint, rect: Rect, img_w: u32, img_h: u32) -> Pos2 {
    let iw = img_w.max(1) as f32;
    let ih = img_h.max(1) as f32;
    egui::pos2(
        rect.min.x + ((pt.x as f32 + 0.5) / iw) * rect.width(),
        rect.min.y + ((pt.y as f32 + 0.5) / ih) * rect.height(),
    )
}

pub fn pixel_rect_to_screen(r: &PixelRect, rect: Rect, img_w: u32, img_h: u32) -> Rect {
    let iw = img_w.max(1) as f32;
    let ih = img_h.max(1) as f32;
    let min = egui::pos2(
        rect.min.x + (r.x as f32 / iw) * rect.width(),
        rect.min.y + (r.y as f32 / ih) * rect.height(),
    );
    let max = egui::pos2(
        rect.min.x + (r.x.saturating_add(r.width) as f32 / iw) * rect.width(),
        rect.min.y + (r.y.saturating_add(r.height) as f32 / ih) * rect.height(),
    );
    Rect::from_min_max(min, max).intersect(rect)
}

pub fn drag_crop(origin: PixelPoint, current: PixelPoint, img_w: u32, img_h: u32) -> PixelRect {
    let max_w = MAX_TEMPLATE_SIDE.min(img_w.max(1));
    let min_w = MIN_TEMPLATE_SIDE.min(max_w);
    let max_h = MAX_TEMPLATE_SIDE.min(img_h.max(1));
    let min_h = MIN_TEMPLATE_SIDE.min(max_h);

    let x0 = origin.x.min(current.x);
    let y0 = origin.y.min(current.y);
    let raw_w = origin.x.abs_diff(current.x).saturating_add(1);
    let raw_h = origin.y.abs_diff(current.y).saturating_add(1);

    let width = raw_w.clamp(min_w, max_w);
    let height = raw_h.clamp(min_h, max_h);
    let x = x0.min(img_w.saturating_sub(width));
    let y = y0.min(img_h.saturating_sub(height));

    PixelRect {
        x,
        y,
        width,
        height,
    }
}

pub fn drag_search(origin: PixelPoint, current: PixelPoint, img_w: u32, img_h: u32) -> PixelRect {
    let x0 = origin.x.min(current.x).min(img_w.saturating_sub(1));
    let y0 = origin.y.min(current.y).min(img_h.saturating_sub(1));
    let max_w = img_w.saturating_sub(x0).max(1);
    let max_h = img_h.saturating_sub(y0).max(1);
    let width = origin.x.abs_diff(current.x).saturating_add(1).min(max_w);
    let height = origin.y.abs_diff(current.y).saturating_add(1).min(max_h);
    PixelRect {
        x: x0,
        y: y0,
        width,
        height,
    }
}

pub fn click_offset_in_crop(point: PixelPoint, crop: &PixelRect) -> PixelPoint {
    let max_x = crop.width.saturating_sub(1);
    let max_y = crop.height.saturating_sub(1);
    PixelPoint {
        x: point.x.saturating_sub(crop.x).min(max_x),
        y: point.y.saturating_sub(crop.y).min(max_y),
    }
}

pub fn clamp_click_to_crop(click: &mut PixelPoint, crop: &PixelRect) {
    click.x = click.x.min(crop.width.saturating_sub(1));
    click.y = click.y.min(crop.height.saturating_sub(1));
}

pub struct AnchorCanvas<'a> {
    pub texture: &'a egui::TextureHandle,
    pub img_w: u32,
    pub img_h: u32,
    pub tool: AnchorTool,
    pub drag_origin: &'a mut Option<PixelPoint>,
    pub crop: &'a mut PixelRect,
    pub search: &'a mut PixelRect,
    pub click: &'a mut PixelPoint,
}

impl AnchorCanvas<'_> {
    pub fn show(self, ui: &mut egui::Ui) -> egui::Response {
        let Self {
            texture,
            img_w,
            img_h,
            tool,
            drag_origin,
            crop,
            search,
            click,
        } = self;
        let tex_size = texture.size_vec2();
        let scale = (ui.available_width().max(1.0) / tex_size.x.max(1.0)).min(1.0);
        let display_size = Vec2::new((tex_size.x * scale).max(1.0), (tex_size.y * scale).max(1.0));

        let (rect, response) = ui.allocate_exact_size(display_size, Sense::click_and_drag());
        let painter = ui.painter_at(rect);

        painter.image(
            texture.id(),
            rect,
            Rect::from_min_max(egui::pos2(0.0, 0.0), egui::pos2(1.0, 1.0)),
            Color32::WHITE,
        );
        painter.rect_stroke(
            rect,
            4.0,
            Stroke::new(1.0, OUTLINE_VARIANT),
            StrokeKind::Inside,
        );

        if response.drag_started()
            && let Some(pos) = ui
                .input(|i| i.pointer.press_origin())
                .or_else(|| response.interact_pointer_pos())
        {
            let origin = screen_to_pixel(pos, rect, img_w, img_h);
            *drag_origin = Some(origin.clone());
            if tool == AnchorTool::ClickPoint {
                *click = click_offset_in_crop(origin, crop);
            }
        }

        if response.dragged()
            && let Some(pos) = response.interact_pointer_pos()
        {
            let current = screen_to_pixel(pos, rect, img_w, img_h);
            let origin = drag_origin.clone().unwrap_or_else(|| current.clone());
            match tool {
                AnchorTool::TemplateCrop => {
                    *crop = drag_crop(origin, current, img_w, img_h);
                    clamp_click_to_crop(click, crop);
                }
                AnchorTool::SearchRegion => {
                    *search = drag_search(origin, current, img_w, img_h);
                }
                AnchorTool::ClickPoint => {
                    *click = click_offset_in_crop(current, crop);
                }
            }
        }

        if response.clicked()
            && tool == AnchorTool::ClickPoint
            && let Some(pos) = response.interact_pointer_pos()
        {
            let current = screen_to_pixel(pos, rect, img_w, img_h);
            *click = click_offset_in_crop(current, crop);
        }

        if response.drag_stopped() {
            *drag_origin = None;
        }

        // Paint search region overlay (dashed blue border + badge).
        let search_screen = pixel_rect_to_screen(search, rect, img_w, img_h);
        if search_screen.width() >= 1.0 && search_screen.height() >= 1.0 {
            painter.rect_filled(search_screen, 2.0, SEARCH_FILL);
            draw_dashed_rect(
                &painter,
                search_screen,
                Stroke::new(1.75, SEARCH_COLOR),
                6.0,
                4.0,
            );
            let badge_text = format!("Search region {}×{}", search.width, search.height);
            let galley = painter.layout_no_wrap(
                badge_text,
                egui::FontId::proportional(11.0),
                Color32::WHITE,
            );
            let badge_size = galley.size() + Vec2::new(8.0, 4.0);
            let badge_y = (search_screen.min.y - badge_size.y - 2.0).max(rect.min.y + 2.0);
            let badge_x = search_screen
                .min
                .x
                .min((rect.max.x - badge_size.x - 2.0).max(rect.min.x + 2.0));
            let badge_rect = Rect::from_min_size(egui::pos2(badge_x, badge_y), badge_size);
            painter.rect_filled(badge_rect, 3.0, SEARCH_COLOR);
            painter.galley(badge_rect.min + Vec2::new(4.0, 2.0), galley, Color32::WHITE);
        }

        // Paint template crop overlay (solid blue border + 4 corner handles).
        let crop_screen = pixel_rect_to_screen(crop, rect, img_w, img_h);
        if crop_screen.width() >= 1.0 && crop_screen.height() >= 1.0 {
            painter.rect_filled(crop_screen, 0.0, CROP_FILL);
            painter.rect_stroke(
                crop_screen,
                0.0,
                Stroke::new(2.0, CROP_COLOR),
                StrokeKind::Middle,
            );
            draw_corner_handles(&painter, crop_screen, CROP_COLOR);
        }

        // Paint click point crosshair inside template crop.
        let click_abs = PixelPoint {
            x: crop.x.saturating_add(click.x).min(img_w.saturating_sub(1)),
            y: crop.y.saturating_add(click.y).min(img_h.saturating_sub(1)),
        };
        let click_screen = pixel_to_screen(click_abs, rect, img_w, img_h);
        draw_crosshair(&painter, click_screen, CROP_COLOR);

        response
    }
}

fn draw_dashed_rect(painter: &egui::Painter, rect: Rect, stroke: Stroke, dash: f32, gap: f32) {
    let corners = [
        (rect.left_top(), rect.right_top()),
        (rect.right_top(), rect.right_bottom()),
        (rect.right_bottom(), rect.left_bottom()),
        (rect.left_bottom(), rect.left_top()),
    ];
    for (a, b) in corners {
        let delta = b - a;
        let len = delta.length();
        if len <= 0.0 {
            continue;
        }
        let dir = delta / len;
        let step = dash + gap;
        let mut t = 0.0;
        while t < len {
            let end = (t + dash).min(len);
            painter.line_segment([a + dir * t, a + dir * end], stroke);
            t += step;
        }
    }
}

fn draw_corner_handles(painter: &egui::Painter, rect: Rect, color: Color32) {
    let half = 3.0;
    for corner in [
        rect.left_top(),
        rect.right_top(),
        rect.left_bottom(),
        rect.right_bottom(),
    ] {
        let handle = Rect::from_center_size(corner, Vec2::splat(half * 2.0));
        painter.rect_filled(handle, 0.0, HANDLE_FILL);
        painter.rect_stroke(handle, 0.0, Stroke::new(1.25, color), StrokeKind::Middle);
    }
}

fn draw_crosshair(painter: &egui::Painter, center: Pos2, color: Color32) {
    let arm = 8.0;
    painter.line_segment(
        [
            egui::pos2(center.x - arm, center.y),
            egui::pos2(center.x + arm, center.y),
        ],
        Stroke::new(1.5, color),
    );
    painter.line_segment(
        [
            egui::pos2(center.x, center.y - arm),
            egui::pos2(center.x, center.y + arm),
        ],
        Stroke::new(1.5, color),
    );
    painter.circle_filled(center, 4.0, color);
    painter.circle_stroke(center, 4.0, Stroke::new(1.5, Color32::WHITE));
}

pub fn decode_anchor_png(
    png_base64: &str,
    expected_w: u32,
    expected_h: u32,
) -> Result<ColorImage, String> {
    if png_base64.is_empty() || png_base64.len() > MAX_ANCHOR_BASE64_BYTES {
        return Err("Template PNG is empty or exceeds size bounds.".into());
    }
    if expected_w == 0 || expected_h == 0 || expected_w > 512 || expected_h > 512 {
        return Err("Template dimensions are outside preview bounds.".into());
    }
    let bytes = STANDARD
        .decode(png_base64)
        .map_err(|_| "Template base64 is invalid.".to_string())?;
    let mut reader = image::ImageReader::with_format(Cursor::new(&bytes), image::ImageFormat::Png);
    let mut limits = image::Limits::default();
    limits.max_image_width = Some(expected_w);
    limits.max_image_height = Some(expected_h);
    limits.max_alloc = Some(4 * 1024 * 1024);
    reader.limits(limits);
    let decoded = reader
        .decode()
        .map_err(|_| "Template PNG could not be decoded.".to_string())?;
    if decoded.width() != expected_w || decoded.height() != expected_h {
        return Err("Template PNG dimensions disagree with metadata.".into());
    }
    let rgba = decoded.into_rgba8();
    Ok(ColorImage::from_rgba_unmultiplied(
        [expected_w as usize, expected_h as usize],
        rgba.as_raw(),
    ))
}

#[derive(Clone)]
struct CachedAnchorPreview {
    fingerprint: u64,
    result: Result<egui::TextureHandle, String>,
}

fn anchor_fingerprint(visual: &VisualAnchor) -> u64 {
    let mut hasher = DefaultHasher::new();
    visual.sha256.hash(&mut hasher);
    visual.width.hash(&mut hasher);
    visual.height.hash(&mut hasher);
    visual.png_base64.hash(&mut hasher);
    hasher.finish()
}

pub fn visual_anchor_preview_ui(ui: &mut egui::Ui, visual: &mut VisualAnchor) {
    let fingerprint = anchor_fingerprint(visual);
    let cache_id = ui.id().with("visual-anchor-preview-cache");
    let cached = ui.data(|data| data.get_temp::<CachedAnchorPreview>(cache_id));
    let decoded_result = match cached {
        Some(entry) if entry.fingerprint == fingerprint => entry.result,
        _ => {
            let result =
                decode_anchor_png(&visual.png_base64, visual.width, visual.height).map(|image| {
                    ui.ctx().load_texture(
                        format!("anchor-template-{fingerprint:x}"),
                        image,
                        egui::TextureOptions::NEAREST,
                    )
                });
            ui.data_mut(|data| {
                data.insert_temp(
                    cache_id,
                    CachedAnchorPreview {
                        fingerprint,
                        result: result.clone(),
                    },
                );
            });
            result
        }
    };

    ui.horizontal(|ui| {
        // Left: magnified decoded template with interactive click crosshair.
        ui.vertical(|ui| {
            ui.small(format!(
                "Template preview ({}×{} px) · click to move crosshair",
                visual.width, visual.height
            ));
            match &decoded_result {
                Ok(texture) => {
                    let tw = visual.width.max(1) as f32;
                    let th = visual.height.max(1) as f32;
                    let target_max = 128.0_f32;
                    let scale = (target_max / tw.max(th)).clamp(2.0, 8.0);
                    let size = Vec2::new((tw * scale).max(48.0), (th * scale).max(48.0));
                    let (rect, response) = ui.allocate_exact_size(size, Sense::click_and_drag());
                    let painter = ui.painter_at(rect);
                    painter.rect_filled(rect, 4.0, SURFACE_LOW);
                    painter.image(
                        texture.id(),
                        rect,
                        Rect::from_min_max(egui::pos2(0.0, 0.0), egui::pos2(1.0, 1.0)),
                        Color32::WHITE,
                    );
                    painter.rect_stroke(
                        rect,
                        4.0,
                        Stroke::new(1.5, CROP_COLOR),
                        StrokeKind::Inside,
                    );
                    if (response.clicked() || response.dragged())
                        && let Some(pos) = response.interact_pointer_pos()
                    {
                        visual.click = screen_to_pixel(pos, rect, visual.width, visual.height);
                    }
                    let click_pos =
                        pixel_to_screen(visual.click.clone(), rect, visual.width, visual.height);
                    draw_crosshair(&painter, click_pos, CROP_COLOR);
                }
                Err(error) => {
                    ui.small(format!("Template preview unavailable: {error}"));
                }
            }
        });

        ui.add_space(12.0);

        // Right: proportional frame schematic showing the search region.
        ui.vertical(|ui| {
            ui.small(format!(
                "Search region schematic ({}×{} in {}×{} frame)",
                visual.search.width, visual.search.height, visual.frame_width, visual.frame_height
            ));
            let fw = visual.frame_width.max(1) as f32;
            let fh = visual.frame_height.max(1) as f32;
            let scale = (180.0 / fw).min(110.0 / fh);
            let schematic_size = Vec2::new((fw * scale).max(48.0), (fh * scale).max(36.0));
            let (rect, _) = ui.allocate_exact_size(schematic_size, Sense::hover());
            let painter = ui.painter_at(rect);
            painter.rect_filled(rect, 4.0, SURFACE_LOW);
            painter.rect_stroke(
                rect,
                4.0,
                Stroke::new(1.0, OUTLINE_VARIANT),
                StrokeKind::Inside,
            );
            let search_rect = pixel_rect_to_screen(
                &visual.search,
                rect,
                visual.frame_width,
                visual.frame_height,
            );
            if search_rect.width() >= 1.0 && search_rect.height() >= 1.0 {
                painter.rect_filled(search_rect, 2.0, SEARCH_FILL);
                draw_dashed_rect(
                    &painter,
                    search_rect,
                    Stroke::new(1.5, SEARCH_COLOR),
                    5.0,
                    3.0,
                );
            }
        });
    });

    if let Some(warning) = search_budget_warning(visual.width, visual.height, &visual.search) {
        ui.colored_label(WARN_COLOR, warning);
    }
}

#[cfg(test)]
mod tests {
    use super::{
        MAX_COMPARED_PIXELS, MAX_SEARCH_PLACEMENTS, click_offset_in_crop, crop_bounds_warning,
        decode_anchor_png, drag_crop, drag_search, pixel_rect_to_screen, pixel_to_screen,
        screen_to_pixel, search_budget, search_budget_warning,
    };
    use crate::editor::{PixelPoint, PixelRect};
    use base64::{Engine, engine::general_purpose::STANDARD};
    use eframe::egui;
    use std::io::Cursor;

    #[test]
    fn coordinate_mapping_round_trips_under_scaling() {
        let widget_rect =
            egui::Rect::from_min_size(egui::pos2(100.0, 50.0), egui::vec2(400.0, 200.0));
        let img_w = 800;
        let img_h = 400;
        let pt = PixelPoint { x: 240, y: 120 };
        let screen = pixel_to_screen(pt.clone(), widget_rect, img_w, img_h);
        let back = screen_to_pixel(screen, widget_rect, img_w, img_h);
        assert_eq!(back.x, pt.x);
        assert_eq!(back.y, pt.y);

        let r = PixelRect {
            x: 200,
            y: 100,
            width: 40,
            height: 20,
        };
        let sr = pixel_rect_to_screen(&r, widget_rect, img_w, img_h);
        assert!((sr.min.x - 200.0).abs() < 0.01);
        assert!((sr.min.y - 100.0).abs() < 0.01);
        assert!((sr.width() - 20.0).abs() < 0.01);
        assert!((sr.height() - 10.0).abs() < 0.01);
    }

    #[test]
    fn drag_crop_clamps_to_template_limits_and_image_bounds() {
        // Tiny drag clamps up to 8x8.
        let small = drag_crop(
            PixelPoint { x: 10, y: 10 },
            PixelPoint { x: 11, y: 12 },
            200,
            200,
        );
        assert_eq!(
            (small.x, small.y, small.width, small.height),
            (10, 10, 8, 8)
        );

        // Huge drag clamps down to 128x128.
        let large = drag_crop(
            PixelPoint { x: 20, y: 30 },
            PixelPoint { x: 300, y: 400 },
            500,
            500,
        );
        assert_eq!(
            (large.x, large.y, large.width, large.height),
            (20, 30, 128, 128)
        );

        // Near bottom-right corner clamps origin inside image bounds.
        let edge = drag_crop(
            PixelPoint { x: 98, y: 98 },
            PixelPoint { x: 99, y: 99 },
            100,
            100,
        );
        assert_eq!(edge.x + edge.width, 100);
        assert_eq!(edge.y + edge.height, 100);
        assert_eq!((edge.width, edge.height), (8, 8));
    }

    #[test]
    fn drag_search_and_click_offset_are_bounded() {
        let search = drag_search(
            PixelPoint { x: 120, y: 80 },
            PixelPoint { x: 20, y: 10 },
            400,
            300,
        );
        assert_eq!(
            (search.x, search.y, search.width, search.height),
            (20, 10, 101, 71)
        );

        let crop = PixelRect {
            x: 50,
            y: 40,
            width: 32,
            height: 24,
        };
        let inside = click_offset_in_crop(PixelPoint { x: 60, y: 50 }, &crop);
        assert_eq!((inside.x, inside.y), (10, 10));

        let outside = click_offset_in_crop(PixelPoint { x: 200, y: 200 }, &crop);
        assert_eq!((outside.x, outside.y), (31, 23));
    }

    #[test]
    fn search_budget_detects_placement_and_compared_pixel_limits() {
        let ok = search_budget(
            32,
            32,
            &PixelRect {
                x: 0,
                y: 0,
                width: 100,
                height: 100,
            },
        );
        assert!(!ok.exceeds_placements);
        assert!(!ok.exceeds_pixels);
        assert!(
            search_budget_warning(
                32,
                32,
                &PixelRect {
                    x: 0,
                    y: 0,
                    width: 100,
                    height: 100,
                }
            )
            .is_none()
        );

        // Exceeds 64M compared pixels with a 64x64 template (4096 px/placement -> > 15,625 placements).
        let heavy_pixels = PixelRect {
            x: 0,
            y: 0,
            width: 300,
            height: 300,
        };
        let budget = search_budget(64, 64, &heavy_pixels);
        assert!(budget.compared_pixels > MAX_COMPARED_PIXELS);
        assert!(budget.exceeds_pixels);
        assert!(search_budget_warning(64, 64, &heavy_pixels).is_some());

        // Exceeds 1M placements with an 8x8 template.
        let huge_placements = PixelRect {
            x: 0,
            y: 0,
            width: 1200,
            height: 1200,
        };
        let budget = search_budget(8, 8, &huge_placements);
        assert!(budget.placements > MAX_SEARCH_PLACEMENTS);
        assert!(budget.exceeds_placements);
        assert!(search_budget_warning(8, 8, &huge_placements).is_some());

        // Crop bounds warning.
        assert!(
            crop_bounds_warning(&PixelRect {
                x: 0,
                y: 0,
                width: 4,
                height: 16
            })
            .is_some()
        );
        assert!(
            crop_bounds_warning(&PixelRect {
                x: 0,
                y: 0,
                width: 16,
                height: 16
            })
            .is_none()
        );
    }

    #[test]
    fn decode_anchor_png_validates_and_decodes_template() {
        let img = image::RgbaImage::from_fn(8, 8, |x, y| {
            image::Rgba([x as u8 * 20, y as u8 * 20, 128, 255])
        });
        let mut png = Vec::new();
        image::DynamicImage::ImageRgba8(img)
            .write_to(&mut Cursor::new(&mut png), image::ImageFormat::Png)
            .unwrap();
        let b64 = STANDARD.encode(&png);
        let decoded = decode_anchor_png(&b64, 8, 8).unwrap();
        assert_eq!(decoded.size, [8, 8]);
        assert!(decode_anchor_png(&b64, 16, 8).is_err());
        assert!(decode_anchor_png("not-valid-base64!!!", 8, 8).is_err());
    }

    #[test]
    fn anchor_canvas_pointer_drag_updates_crop_search_and_click() {
        use super::{AnchorCanvas, AnchorTool};
        use egui_kittest::Harness;

        struct State {
            tool: AnchorTool,
            drag_origin: Option<PixelPoint>,
            crop: PixelRect,
            search: PixelRect,
            click: PixelPoint,
            rect: egui::Rect,
            texture: Option<egui::TextureHandle>,
        }

        let state = State {
            tool: AnchorTool::TemplateCrop,
            drag_origin: None,
            crop: PixelRect {
                x: 0,
                y: 0,
                width: 32,
                height: 32,
            },
            search: PixelRect {
                x: 0,
                y: 0,
                width: 100,
                height: 100,
            },
            click: PixelPoint { x: 16, y: 16 },
            rect: egui::Rect::NOTHING,
            texture: None,
        };

        let mut harness = Harness::builder()
            .with_size(egui::vec2(300.0, 200.0))
            .build_ui_state(
                |ui, s: &mut State| {
                    let texture = s.texture.get_or_insert_with(|| {
                        let image = egui::ColorImage::filled([200, 100], egui::Color32::WHITE);
                        ui.ctx()
                            .load_texture("canvas-test", image, egui::TextureOptions::LINEAR)
                    });
                    let response = AnchorCanvas {
                        texture,
                        img_w: 200,
                        img_h: 100,
                        tool: s.tool,
                        drag_origin: &mut s.drag_origin,
                        crop: &mut s.crop,
                        search: &mut s.search,
                        click: &mut s.click,
                    }
                    .show(ui);
                    s.rect = response.rect;
                },
                state,
            );
        harness.run_steps(2);
        let origin = harness.state().rect.min;

        // Drag TemplateCrop from (20, 10) to (60, 40) -> 41x31 crop at (20, 10).
        let start = origin + egui::vec2(20.0, 10.0);
        let end = origin + egui::vec2(60.0, 40.0);
        harness.event(egui::Event::PointerMoved(start));
        harness.event(egui::Event::PointerButton {
            pos: start,
            button: egui::PointerButton::Primary,
            pressed: true,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(1);
        harness.event(egui::Event::PointerMoved(end));
        harness.run_steps(1);
        harness.event(egui::Event::PointerButton {
            pos: end,
            button: egui::PointerButton::Primary,
            pressed: false,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(1);
        assert_eq!(harness.state().crop.x, 20);
        assert_eq!(harness.state().crop.y, 10);
        assert_eq!(harness.state().crop.width, 41);
        assert_eq!(harness.state().crop.height, 31);

        // Drag SearchRegion from (10, 5) to (110, 85) -> 101x81 search at (10, 5).
        harness.state_mut().tool = AnchorTool::SearchRegion;
        let s_start = origin + egui::vec2(10.0, 5.0);
        let s_end = origin + egui::vec2(110.0, 85.0);
        harness.event(egui::Event::PointerMoved(s_start));
        harness.event(egui::Event::PointerButton {
            pos: s_start,
            button: egui::PointerButton::Primary,
            pressed: true,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(1);
        harness.event(egui::Event::PointerMoved(s_end));
        harness.run_steps(1);
        harness.event(egui::Event::PointerButton {
            pos: s_end,
            button: egui::PointerButton::Primary,
            pressed: false,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(1);
        assert_eq!(harness.state().search.x, 10);
        assert_eq!(harness.state().search.y, 5);
        assert_eq!(harness.state().search.width, 101);
        assert_eq!(harness.state().search.height, 81);

        // Click inside crop at (35, 22) -> click offset (15, 12) relative to crop (20, 10).
        harness.state_mut().tool = AnchorTool::ClickPoint;
        let click_pos = origin + egui::vec2(35.0, 22.0);
        harness.event(egui::Event::PointerMoved(click_pos));
        harness.event(egui::Event::PointerButton {
            pos: click_pos,
            button: egui::PointerButton::Primary,
            pressed: true,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(1);
        harness.event(egui::Event::PointerButton {
            pos: click_pos,
            button: egui::PointerButton::Primary,
            pressed: false,
            modifiers: egui::Modifiers::NONE,
        });
        harness.run_steps(1);
        assert_eq!(harness.state().click.x, 15);
        assert_eq!(harness.state().click.y, 12);
    }
}
