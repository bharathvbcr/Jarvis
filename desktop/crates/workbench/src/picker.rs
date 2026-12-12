//! Coordinate mapping, bounding-box hit-testing, and hierarchical accessibility
//! tree construction for visual element picking on captured screenshots.

use crate::model::{Bounds, Node, Observation, Screenshot, Window};
use eframe::egui;
use std::collections::{BTreeMap, HashMap, HashSet};

#[derive(Clone, Copy, Debug, PartialEq)]
pub struct PixelBox {
    pub x: f64,
    pub y: f64,
    pub width: f64,
    pub height: f64,
}

impl PixelBox {
    pub fn contains(&self, px: f64, py: f64) -> bool {
        px >= self.x && px <= self.x + self.width && py >= self.y && py <= self.y + self.height
    }

    pub fn area(&self) -> f64 {
        self.width * self.height
    }
}

fn valid_bounds(b: &Bounds) -> bool {
    b.x.is_finite()
        && b.y.is_finite()
        && b.width.is_finite()
        && b.height.is_finite()
        && b.width > 0.0
        && b.height > 0.0
}

/// Maps `node.bounds` (logical window/screen coordinates) into `screenshot` pixel
/// coordinates using `window.bounds` (origin and logical size), matching Manvi's
/// `sensitivePixelRect` scaling across both 1x and HiDPI (e.g. 2x) displays.
///
/// Returns `None` when window or node geometry is absent, non-finite, degenerate,
/// or completely outside the screenshot bounds.
pub fn node_pixel_box(node: &Node, window: &Window, screenshot: &Screenshot) -> Option<PixelBox> {
    if screenshot.width == 0 || screenshot.height == 0 {
        return None;
    }
    let wb = window.bounds.as_ref().filter(|b| valid_bounds(b))?;
    let nb = node.bounds.as_ref().filter(|b| valid_bounds(b))?;
    let sx = f64::from(screenshot.width) / wb.width;
    let sy = f64::from(screenshot.height) / wb.height;
    if !sx.is_finite() || !sy.is_finite() || sx <= 0.0 || sy <= 0.0 {
        return None;
    }
    let x = (nb.x - wb.x) * sx;
    let y = (nb.y - wb.y) * sy;
    let width = nb.width * sx;
    let height = nb.height * sy;
    let sw = f64::from(screenshot.width);
    let sh = f64::from(screenshot.height);
    if x + width <= 0.0 || y + height <= 0.0 || x >= sw || y >= sh {
        return None;
    }
    Some(PixelBox {
        x,
        y,
        width,
        height,
    })
}

/// Maps a screenshot pixel box onto the rendered `egui::Image` rectangle on screen,
/// clamped to `image_rect`.
pub fn pixel_box_to_screen_rect(
    pixel_box: PixelBox,
    screenshot: &Screenshot,
    image_rect: egui::Rect,
) -> Option<egui::Rect> {
    if screenshot.width == 0
        || screenshot.height == 0
        || image_rect.width() <= 0.0
        || image_rect.height() <= 0.0
    {
        return None;
    }
    let rx = image_rect.width() / screenshot.width as f32;
    let ry = image_rect.height() / screenshot.height as f32;
    let min = egui::pos2(
        image_rect.left() + (pixel_box.x as f32) * rx,
        image_rect.top() + (pixel_box.y as f32) * ry,
    );
    let max = egui::pos2(
        image_rect.left() + ((pixel_box.x + pixel_box.width) as f32) * rx,
        image_rect.top() + ((pixel_box.y + pixel_box.height) as f32) * ry,
    );
    let rect = egui::Rect::from_min_max(min, max).intersect(image_rect);
    if rect.width() <= 0.0 || rect.height() <= 0.0 {
        return None;
    }
    Some(rect)
}

/// Converts a pointer position inside `image_rect` into screenshot pixel coordinates.
pub fn screen_pos_to_pixel(
    pos: egui::Pos2,
    screenshot: &Screenshot,
    image_rect: egui::Rect,
) -> Option<(f64, f64)> {
    if screenshot.width == 0
        || screenshot.height == 0
        || image_rect.width() <= 0.0
        || image_rect.height() <= 0.0
        || !image_rect.contains(pos)
    {
        return None;
    }
    let px = f64::from(pos.x - image_rect.left()) / f64::from(image_rect.width())
        * f64::from(screenshot.width);
    let py = f64::from(pos.y - image_rect.top()) / f64::from(image_rect.height())
        * f64::from(screenshot.height);
    Some((px, py))
}

/// Returns the index of the smallest enclosing node at screenshot pixel `(px, py)`.
/// Ties in area are broken by deepest `native_path`, then later node index.
pub fn hit_test_pixel(
    nodes: &[Node],
    window: &Window,
    screenshot: &Screenshot,
    px: f64,
    py: f64,
) -> Option<usize> {
    let mut best: Option<(usize, f64, usize)> = None;
    for (index, node) in nodes.iter().enumerate() {
        let Some(pbox) = node_pixel_box(node, window, screenshot) else {
            continue;
        };
        if !pbox.contains(px, py) {
            continue;
        }
        let area = pbox.area();
        let depth = node.native_path.len();
        let better = match best {
            None => true,
            Some((best_idx, best_area, best_depth)) => {
                if (area - best_area).abs() > 1e-6 {
                    area < best_area
                } else if depth != best_depth {
                    depth > best_depth
                } else {
                    index > best_idx
                }
            }
        };
        if better {
            best = Some((index, area, depth));
        }
    }
    best.map(|(idx, _, _)| idx)
}

/// Reports whether the observation carries enough window and node geometry to render
/// interactive bounding-box overlays on the screenshot.
pub fn has_overlay_geometry(observation: &Observation) -> bool {
    observation
        .nodes
        .iter()
        .any(|node| node_pixel_box(node, &observation.window, &observation.screenshot).is_some())
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct TreeItem {
    pub node_index: usize,
    pub children: Vec<TreeItem>,
}

/// Builds a hierarchical accessibility tree from `Node.native_path` (with `Node.parent`
/// fallback when `native_path` has no matching ancestor prefix).
pub fn build_tree(nodes: &[Node]) -> Vec<TreeItem> {
    let mut by_path: BTreeMap<&[u32], usize> = BTreeMap::new();
    let mut by_id: HashMap<&str, usize> = HashMap::new();
    for (idx, node) in nodes.iter().enumerate() {
        if !node.native_path.is_empty() {
            by_path.entry(node.native_path.as_slice()).or_insert(idx);
        }
        if !node.id.is_empty() {
            by_id.entry(node.id.as_str()).or_insert(idx);
        }
    }

    let mut parent_of: Vec<Option<usize>> = vec![None; nodes.len()];
    for (idx, node) in nodes.iter().enumerate() {
        let mut found = None;
        if node.native_path.len() > 1 {
            for prefix_len in (1..node.native_path.len()).rev() {
                if let Some(&p) = by_path.get(&node.native_path[..prefix_len])
                    && p != idx
                {
                    found = Some(p);
                    break;
                }
            }
        }
        if found.is_none()
            && let Some(parent_id) = node.parent.as_deref()
            && let Some(&p) = by_id.get(parent_id)
            && p != idx
        {
            found = Some(p);
        }
        parent_of[idx] = found;
    }

    // Break any accidental cycles (e.g. malformed parent IDs) so recursion terminates.
    for idx in 0..nodes.len() {
        let mut seen = HashSet::new();
        let mut cur = parent_of[idx];
        while let Some(p) = cur {
            if p == idx || !seen.insert(p) {
                parent_of[idx] = None;
                break;
            }
            cur = parent_of[p];
        }
    }

    let mut children_map: Vec<Vec<usize>> = vec![Vec::new(); nodes.len()];
    let mut roots = Vec::new();
    for (idx, parent) in parent_of.iter().enumerate() {
        match parent {
            Some(p) => children_map[*p].push(idx),
            None => roots.push(idx),
        }
    }

    fn assemble(idx: usize, children_map: &[Vec<usize>]) -> TreeItem {
        let children = children_map[idx]
            .iter()
            .map(|&child| assemble(child, children_map))
            .collect();
        TreeItem {
            node_index: idx,
            children,
        }
    }

    roots
        .into_iter()
        .map(|root| assemble(root, &children_map))
        .collect()
}

pub fn node_matches_search(node: &Node, query_lower: &str) -> bool {
    if query_lower.is_empty() {
        return true;
    }
    node.id.to_lowercase().contains(query_lower)
        || node.role.to_lowercase().contains(query_lower)
        || node.name.to_lowercase().contains(query_lower)
        || node
            .identifier
            .as_deref()
            .is_some_and(|s| s.to_lowercase().contains(query_lower))
        || node
            .value
            .as_deref()
            .is_some_and(|s| s.to_lowercase().contains(query_lower))
}

/// Filters a tree by `query`, keeping any node that matches or has a matching descendant.
pub fn filter_tree(items: &[TreeItem], nodes: &[Node], query: &str) -> Vec<TreeItem> {
    let q = query.trim().to_lowercase();
    if q.is_empty() {
        return items.to_vec();
    }
    fn filter_item(item: &TreeItem, nodes: &[Node], q: &str) -> Option<TreeItem> {
        let filtered_children: Vec<TreeItem> = item
            .children
            .iter()
            .filter_map(|child| filter_item(child, nodes, q))
            .collect();
        let self_matches = nodes
            .get(item.node_index)
            .is_some_and(|n| node_matches_search(n, q));
        if self_matches || !filtered_children.is_empty() {
            Some(TreeItem {
                node_index: item.node_index,
                children: filtered_children,
            })
        } else {
            None
        }
    }
    items
        .iter()
        .filter_map(|item| filter_item(item, nodes, &q))
        .collect()
}

/// Checks whether `item` or any of its descendants has `node.id == target_id`.
pub fn tree_contains_node_id(item: &TreeItem, nodes: &[Node], target_id: &str) -> bool {
    if nodes
        .get(item.node_index)
        .is_some_and(|n| n.id == target_id)
    {
        return true;
    }
    item.children
        .iter()
        .any(|child| tree_contains_node_id(child, nodes, target_id))
}

/// Resolves the nearest named ancestor for `node_index` using `native_path` prefixes
/// (or `Node.parent` fallback).
pub fn parent_ancestor_name(nodes: &[Node], node_index: usize) -> String {
    let Some(node) = nodes.get(node_index) else {
        return String::new();
    };
    let mut by_path: BTreeMap<&[u32], usize> = BTreeMap::new();
    let mut by_id: HashMap<&str, usize> = HashMap::new();
    for (idx, n) in nodes.iter().enumerate() {
        if !n.native_path.is_empty() {
            by_path.entry(n.native_path.as_slice()).or_insert(idx);
        }
        if !n.id.is_empty() {
            by_id.entry(n.id.as_str()).or_insert(idx);
        }
    }

    if node.native_path.len() > 1 {
        for prefix_len in (1..node.native_path.len()).rev() {
            if let Some(&p) = by_path.get(&node.native_path[..prefix_len])
                && p != node_index
            {
                let name = nodes[p].name.trim();
                if !name.is_empty() {
                    return name.to_string();
                }
            }
        }
    }

    let mut seen = HashSet::new();
    let mut cur = node.parent.as_deref();
    while let Some(parent_id) = cur {
        let Some(&p) = by_id.get(parent_id) else {
            break;
        };
        if p == node_index || !seen.insert(p) {
            break;
        }
        let name = nodes[p].name.trim();
        if !name.is_empty() {
            return name.to_string();
        }
        cur = nodes[p].parent.as_deref();
    }

    String::new()
}

/// Generates a clean default target key from a picked node's name, identifier, or role.
pub fn suggest_target_key(node: &Node) -> String {
    let raw = if !node.name.trim().is_empty() {
        node.name.as_str()
    } else if let Some(id) = node.identifier.as_deref().filter(|s| !s.trim().is_empty()) {
        id
    } else if !node.role.trim().is_empty() {
        node.role.as_str()
    } else {
        "picked_target"
    };
    let mut key = String::new();
    let mut prev_sep = false;
    for ch in raw.chars() {
        if ch.is_ascii_alphanumeric() {
            key.push(ch.to_ascii_lowercase());
            prev_sep = false;
        } else if !prev_sep && !key.is_empty() {
            key.push('_');
            prev_sep = true;
        }
        if key.len() >= 48 {
            break;
        }
    }
    let trimmed = key.trim_matches('_').to_string();
    if trimmed.is_empty() {
        "picked_target".into()
    } else {
        trimmed
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_node(
        id: &str,
        role: &str,
        name: &str,
        native_path: Vec<u32>,
        bounds: Option<Bounds>,
    ) -> Node {
        Node {
            id: id.into(),
            role: role.into(),
            name: name.into(),
            value: None,
            enabled: true,
            editable: false,
            actions: vec!["press".into()],
            native_path,
            identifier: None,
            parent: None,
            bounds,
        }
    }

    #[test]
    fn maps_bounds_accurately_for_1x_and_2x_hidpi_displays() {
        let node = sample_node(
            "btn",
            "button",
            "Submit",
            vec![0, 1],
            Some(Bounds {
                x: 150.0,
                y: 220.0,
                width: 80.0,
                height: 30.0,
            }),
        );

        // Standard 1x display with non-zero window origin (100, 200).
        let win_1x = Window {
            pid: 1,
            window_id: 10,
            title: "Bank".into(),
            foreground: true,
            bounds: Some(Bounds {
                x: 100.0,
                y: 200.0,
                width: 800.0,
                height: 600.0,
            }),
            scale: Some(1.0),
        };
        let shot_1x = Screenshot {
            mime_type: "image/png".into(),
            base64: String::new(),
            width: 800,
            height: 600,
        };
        let box_1x = node_pixel_box(&node, &win_1x, &shot_1x).unwrap();
        assert_eq!(
            box_1x,
            PixelBox {
                x: 50.0,
                y: 20.0,
                width: 80.0,
                height: 30.0,
            }
        );

        // HiDPI 2x display: logical window 800x600, screenshot 1600x1200.
        let win_2x = Window {
            scale: Some(2.0),
            ..win_1x.clone()
        };
        let shot_2x = Screenshot {
            mime_type: "image/png".into(),
            base64: String::new(),
            width: 1600,
            height: 1200,
        };
        let box_2x = node_pixel_box(&node, &win_2x, &shot_2x).unwrap();
        assert_eq!(
            box_2x,
            PixelBox {
                x: 100.0,
                y: 40.0,
                width: 160.0,
                height: 60.0,
            }
        );
    }

    #[test]
    fn hit_test_picks_smallest_enclosing_nested_node() {
        let window = Window {
            pid: 1,
            window_id: 1,
            title: "App".into(),
            foreground: true,
            bounds: Some(Bounds {
                x: 10.0,
                y: 20.0,
                width: 500.0,
                height: 400.0,
            }),
            scale: Some(2.0),
        };
        let screenshot = Screenshot {
            mime_type: "image/png".into(),
            base64: String::new(),
            width: 1000,
            height: 800,
        };
        let nodes = vec![
            sample_node(
                "root",
                "window",
                "App",
                vec![0],
                Some(Bounds {
                    x: 10.0,
                    y: 20.0,
                    width: 500.0,
                    height: 400.0,
                }),
            ),
            sample_node(
                "panel",
                "group",
                "Lookup Form",
                vec![0, 0],
                Some(Bounds {
                    x: 30.0,
                    y: 40.0,
                    width: 300.0,
                    height: 200.0,
                }),
            ),
            sample_node(
                "search_btn",
                "button",
                "Search",
                vec![0, 0, 1],
                Some(Bounds {
                    x: 60.0,
                    y: 70.0,
                    width: 80.0,
                    height: 30.0,
                }),
            ),
        ];

        // Logical (80, 80) -> relative (70, 60) -> 2x pixel (140, 120), inside search_btn.
        assert_eq!(
            hit_test_pixel(&nodes, &window, &screenshot, 140.0, 120.0),
            Some(2)
        );
        // Logical (200, 150) -> relative (190, 130) -> 2x pixel (380, 260), inside panel only.
        assert_eq!(
            hit_test_pixel(&nodes, &window, &screenshot, 380.0, 260.0),
            Some(1)
        );
        // Logical (450, 350) -> relative (440, 330) -> 2x pixel (880, 660), inside root only.
        assert_eq!(
            hit_test_pixel(&nodes, &window, &screenshot, 880.0, 660.0),
            Some(0)
        );
        // Outside screenshot.
        assert_eq!(
            hit_test_pixel(&nodes, &window, &screenshot, 1200.0, 900.0),
            None
        );
    }

    #[test]
    fn absent_window_bounds_falls_back_gracefully() {
        let obs = Observation {
            observation_id: "obs-1".into(),
            epoch: 1,
            complete: true,
            truncated_reason: String::new(),
            window: Window {
                pid: 1,
                window_id: 1,
                title: "Legacy".into(),
                foreground: true,
                bounds: None,
                scale: None,
            },
            nodes: vec![sample_node(
                "n1",
                "button",
                "OK",
                vec![0, 1],
                Some(Bounds {
                    x: 0.0,
                    y: 0.0,
                    width: 50.0,
                    height: 20.0,
                }),
            )],
            screenshot: Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 400,
                height: 300,
            },
        };
        assert!(!has_overlay_geometry(&obs));
        assert_eq!(
            hit_test_pixel(&obs.nodes, &obs.window, &obs.screenshot, 10.0, 10.0),
            None
        );
    }

    #[test]
    fn builds_and_filters_tree_from_native_path_and_resolves_ancestor() {
        let nodes = vec![
            sample_node("root", "window", "Bank App", vec![0], None),
            sample_node("form", "group", "Member Lookup", vec![0, 1], None),
            sample_node("search", "button", "Search", vec![0, 1, 0], None),
            sample_node("cancel", "button", "Cancel", vec![0, 2], None),
        ];
        let tree = build_tree(&nodes);
        assert_eq!(tree.len(), 1);
        assert_eq!(tree[0].node_index, 0);
        assert_eq!(tree[0].children.len(), 2);
        assert_eq!(tree[0].children[0].node_index, 1);
        assert_eq!(tree[0].children[0].children[0].node_index, 2);
        assert_eq!(tree[0].children[1].node_index, 3);

        // Parent ancestor of "search" is "Member Lookup".
        assert_eq!(parent_ancestor_name(&nodes, 2), "Member Lookup");

        // Filtering for "search" keeps root -> form -> search, excluding cancel.
        let filtered = filter_tree(&tree, &nodes, "search");
        assert_eq!(filtered.len(), 1);
        assert_eq!(filtered[0].children.len(), 1);
        assert_eq!(filtered[0].children[0].node_index, 1);
        assert_eq!(filtered[0].children[0].children[0].node_index, 2);
    }
}
