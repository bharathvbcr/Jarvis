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

fn break_parent_cycles(parent_of: &mut [Option<usize>]) {
    for idx in 0..parent_of.len() {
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
}

fn assemble_tree(parent_of: &[Option<usize>]) -> Vec<TreeItem> {
    let mut children_map: Vec<Vec<usize>> = vec![Vec::new(); parent_of.len()];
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
    break_parent_cycles(&mut parent_of);

    assemble_tree(&parent_of)
}

/// Per-observation cache for the accessibility tree, filtered tree, node/ancestor
/// lookup indices, and picked-node ancestor set used by `Workbench::frame_ui`.
#[derive(Default, Debug)]
pub struct FrameTreeCache {
    base_key: Option<(String, u64, usize)>,
    full_tree: Vec<TreeItem>,
    parent_of: Vec<Option<usize>>,
    node_index_by_id: HashMap<String, usize>,
    duplicate_node_indices_by_id: HashMap<String, Vec<usize>>,
    node_index_by_path: HashMap<Vec<u32>, usize>,
    overlay_ready: bool,

    filtered_key: Option<(String, String)>,
    filtered_tree: Vec<TreeItem>,

    picked_key: Option<(String, String)>,
    picked_ancestors: HashSet<usize>,

    tree_builds: u64,
    filter_builds: u64,
    picked_ancestor_builds: u64,
}

impl FrameTreeCache {
    pub fn clear(&mut self) {
        self.base_key = None;
        self.full_tree.clear();
        self.parent_of.clear();
        self.node_index_by_id.clear();
        self.duplicate_node_indices_by_id.clear();
        self.node_index_by_path.clear();
        self.overlay_ready = false;
        self.filtered_key = None;
        self.filtered_tree.clear();
        self.picked_key = None;
        self.picked_ancestors.clear();
    }

    /// Ensures the base observation index is built for `observation`, keyed by
    /// `(observation_id, epoch, node_count)`.
    pub fn ensure_observation(&mut self, observation: &Observation) {
        let same_base = self.base_key.as_ref().is_some_and(|(id, epoch, len)| {
            id == &observation.observation_id
                && *epoch == observation.epoch
                && *len == observation.nodes.len()
        });
        if same_base {
            return;
        }

        let nodes = &observation.nodes;
        self.node_index_by_id.clear();
        self.duplicate_node_indices_by_id.clear();
        self.node_index_by_path.clear();
        self.node_index_by_id.reserve(nodes.len());
        self.node_index_by_path.reserve(nodes.len());

        for (idx, node) in nodes.iter().enumerate() {
            if !node.native_path.is_empty() {
                self.node_index_by_path
                    .entry(node.native_path.clone())
                    .or_insert(idx);
            }
            if let Some(&first_idx) = self.node_index_by_id.get(&node.id) {
                self.duplicate_node_indices_by_id
                    .entry(node.id.clone())
                    .or_insert_with(|| vec![first_idx])
                    .push(idx);
            } else {
                self.node_index_by_id.insert(node.id.clone(), idx);
            }
        }

        self.parent_of.clear();
        self.parent_of.resize(nodes.len(), None);
        for (idx, node) in nodes.iter().enumerate() {
            let mut found = None;
            if node.native_path.len() > 1 {
                for prefix_len in (1..node.native_path.len()).rev() {
                    if let Some(&p) = self.node_index_by_path.get(&node.native_path[..prefix_len])
                        && p != idx
                    {
                        found = Some(p);
                        break;
                    }
                }
            }
            if found.is_none()
                && let Some(parent_id) = node.parent.as_deref()
                && !parent_id.is_empty()
                && let Some(&p) = self.node_index_by_id.get(parent_id)
                && p != idx
            {
                found = Some(p);
            }
            self.parent_of[idx] = found;
        }

        break_parent_cycles(&mut self.parent_of);
        self.full_tree = assemble_tree(&self.parent_of);
        self.overlay_ready = has_overlay_geometry(observation);
        self.base_key = Some((
            observation.observation_id.clone(),
            observation.epoch,
            nodes.len(),
        ));

        // Invalidate derived caches whenever the base observation changes.
        self.filtered_key = None;
        self.filtered_tree.clear();
        self.picked_key = None;
        self.picked_ancestors.clear();
        self.tree_builds += 1;
    }

    pub fn overlay_ready(&self) -> bool {
        self.overlay_ready
    }

    pub fn node_index_by_id(&self, id: &str) -> Option<usize> {
        self.node_index_by_id.get(id).copied()
    }

    /// Resolves the nearest named ancestor for `node_index` using the cached
    /// `native_path` and `node_index_by_id` lookup tables, preserving exact
    /// parity with [`parent_ancestor_name`].
    pub fn parent_ancestor_name(&self, nodes: &[Node], node_index: usize) -> String {
        let Some(node) = nodes.get(node_index) else {
            return String::new();
        };
        if node.native_path.len() > 1 {
            for prefix_len in (1..node.native_path.len()).rev() {
                if let Some(&p) = self.node_index_by_path.get(&node.native_path[..prefix_len])
                    && p != node_index
                    && let Some(parent_node) = nodes.get(p)
                {
                    let name = parent_node.name.trim();
                    if !name.is_empty() {
                        return name.to_string();
                    }
                }
            }
        }

        let mut seen = HashSet::new();
        let mut cur = node.parent.as_deref();
        while let Some(parent_id) = cur {
            if parent_id.is_empty() {
                break;
            }
            let Some(&p) = self.node_index_by_id.get(parent_id) else {
                break;
            };
            if p == node_index || !seen.insert(p) {
                break;
            }
            let Some(parent_node) = nodes.get(p) else {
                break;
            };
            let name = parent_node.name.trim();
            if !name.is_empty() {
                return name.to_string();
            }
            cur = parent_node.parent.as_deref();
        }

        String::new()
    }

    fn ensure_picked_ancestors(&mut self, observation_id: &str, picked_node_id: Option<&str>) {
        let Some(picked_id) = picked_node_id else {
            if self.picked_key.is_some() || !self.picked_ancestors.is_empty() {
                self.picked_key = None;
                self.picked_ancestors.clear();
            }
            return;
        };

        let same_picked = self
            .picked_key
            .as_ref()
            .is_some_and(|(obs_id, pid)| obs_id == observation_id && pid == picked_id);
        if same_picked {
            return;
        }

        self.picked_ancestors.clear();
        if let Some(indices) = self.duplicate_node_indices_by_id.get(picked_id) {
            for &start_idx in indices {
                let mut cur = Some(start_idx);
                while let Some(node_idx) = cur {
                    if !self.picked_ancestors.insert(node_idx) {
                        break;
                    }
                    cur = self.parent_of.get(node_idx).copied().flatten();
                }
            }
        } else if let Some(&start_idx) = self.node_index_by_id.get(picked_id) {
            let mut cur = Some(start_idx);
            while let Some(node_idx) = cur {
                if !self.picked_ancestors.insert(node_idx) {
                    break;
                }
                cur = self.parent_of.get(node_idx).copied().flatten();
            }
        }
        self.picked_key = Some((observation_id.to_string(), picked_id.to_string()));
        self.picked_ancestor_builds += 1;
    }

    /// Returns `(visible_tree, picked_ancestors)` for the given observation, search
    /// query, and picked node ID. Borrows `&full_tree` directly when `query` is empty.
    pub fn ensure_visible_tree_and_picked_ancestors(
        &mut self,
        observation: &Observation,
        query: &str,
        picked_node_id: Option<&str>,
    ) -> (&[TreeItem], &HashSet<usize>) {
        self.ensure_observation(observation);
        self.ensure_picked_ancestors(&observation.observation_id, picked_node_id);

        let trimmed = query.trim();
        if trimmed.is_empty() {
            return (&self.full_tree, &self.picked_ancestors);
        }

        let query_lower = trimmed.to_lowercase();
        let same_filter = self
            .filtered_key
            .as_ref()
            .is_some_and(|(obs_id, q)| obs_id == &observation.observation_id && q == &query_lower);
        if !same_filter {
            self.filtered_tree = filter_tree(&self.full_tree, &observation.nodes, &query_lower);
            self.filtered_key = Some((observation.observation_id.clone(), query_lower));
            self.filter_builds += 1;
        }

        (&self.filtered_tree, &self.picked_ancestors)
    }

    #[cfg(test)]
    pub(crate) fn tree_builds(&self) -> u64 {
        self.tree_builds
    }

    #[cfg(test)]
    pub(crate) fn filter_builds(&self) -> u64 {
        self.filter_builds
    }

    #[cfg(test)]
    pub(crate) fn picked_ancestor_builds(&self) -> u64 {
        self.picked_ancestor_builds
    }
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

    fn sample_observation(id: &str, epoch: u64, nodes: Vec<Node>) -> Observation {
        Observation {
            observation_id: id.into(),
            epoch,
            complete: true,
            truncated_reason: String::new(),
            window: Window {
                pid: 1,
                window_id: 1,
                title: "Bank App".into(),
                foreground: true,
                bounds: Some(Bounds {
                    x: 0.0,
                    y: 0.0,
                    width: 1000.0,
                    height: 800.0,
                }),
                scale: Some(1.0),
            },
            nodes,
            screenshot: Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 1000,
                height: 800,
            },
        }
    }

    fn assert_picked_ancestors_parity(
        items: &[TreeItem],
        nodes: &[Node],
        target_id: &str,
        picked_ancestors: &HashSet<usize>,
    ) {
        for item in items {
            assert_eq!(
                picked_ancestors.contains(&item.node_index),
                tree_contains_node_id(item, nodes, target_id),
                "picked_ancestors parity mismatch at node_index={} target_id={}",
                item.node_index,
                target_id
            );
            assert_picked_ancestors_parity(&item.children, nodes, target_id, picked_ancestors);
        }
    }

    #[test]
    fn frame_tree_cache_reuses_and_invalidates_on_observation_query_and_pick_changes() {
        let nodes = vec![
            sample_node("root", "window", "Bank App", vec![0], None),
            sample_node("form", "group", "Member Lookup", vec![0, 1], None),
            sample_node("search", "button", "Search", vec![0, 1, 0], None),
            sample_node("cancel", "button", "Cancel", vec![0, 2], None),
        ];
        let mut obs = sample_observation("obs-1", 1, nodes);
        let mut cache = FrameTreeCache::default();

        // First call with empty query builds base tree only (zero filter builds).
        let (visible, ancestors) =
            cache.ensure_visible_tree_and_picked_ancestors(&obs, "   ", None);
        assert_eq!(visible.len(), 1);
        assert!(ancestors.is_empty());
        assert_eq!(cache.tree_builds(), 1);
        assert_eq!(cache.filter_builds(), 0);
        assert_eq!(cache.picked_ancestor_builds(), 0);

        // Repeated calls on same observation and empty query perform zero rebuilds.
        for _ in 0..5 {
            let (visible, ancestors) =
                cache.ensure_visible_tree_and_picked_ancestors(&obs, "", None);
            assert_eq!(visible.len(), 1);
            assert!(ancestors.is_empty());
        }
        assert_eq!(cache.tree_builds(), 1);
        assert_eq!(cache.filter_builds(), 0);

        // Filtering builds once and reuses across case/whitespace-equivalent queries.
        let (filtered, _) = cache.ensure_visible_tree_and_picked_ancestors(&obs, " Search ", None);
        assert_eq!(filtered.len(), 1);
        assert_eq!(filtered[0].children.len(), 1);
        assert_eq!(cache.tree_builds(), 1);
        assert_eq!(cache.filter_builds(), 1);

        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "search", None);
        assert_eq!(cache.filter_builds(), 1);

        // Changing query rebuilds filtered tree only, not base tree.
        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "cancel", None);
        assert_eq!(cache.tree_builds(), 1);
        assert_eq!(cache.filter_builds(), 2);

        // Clearing query returns full_tree directly without incrementing filter_builds.
        let (full, _) = cache.ensure_visible_tree_and_picked_ancestors(&obs, "", None);
        assert_eq!(full[0].children.len(), 2);
        assert_eq!(cache.tree_builds(), 1);
        assert_eq!(cache.filter_builds(), 2);

        // Picking a node computes picked_ancestors once and reuses it.
        let (_, ancestors) =
            cache.ensure_visible_tree_and_picked_ancestors(&obs, "", Some("search"));
        assert!(ancestors.contains(&0));
        assert!(ancestors.contains(&1));
        assert!(ancestors.contains(&2));
        assert!(!ancestors.contains(&3));
        assert_eq!(cache.picked_ancestor_builds(), 1);

        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "", Some("search"));
        assert_eq!(cache.picked_ancestor_builds(), 1);

        // Changing epoch invalidates base, filtered, and picked caches.
        obs.epoch = 2;
        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "cancel", Some("search"));
        assert_eq!(cache.tree_builds(), 2);
        assert_eq!(cache.filter_builds(), 3);
        assert_eq!(cache.picked_ancestor_builds(), 2);

        // Changing node_count invalidates base cache.
        obs.nodes
            .push(sample_node("help", "button", "Help", vec![0, 3], None));
        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "", None);
        assert_eq!(cache.tree_builds(), 3);

        // Changing observation_id invalidates base cache.
        obs.observation_id = "obs-2".into();
        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "", None);
        assert_eq!(cache.tree_builds(), 4);

        // Explicit clear forces rebuild on next access.
        cache.clear();
        assert_eq!(cache.node_index_by_id("root"), None);
        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "", None);
        assert_eq!(cache.tree_builds(), 5);
        assert_eq!(cache.node_index_by_id("root"), Some(0));
    }

    #[test]
    fn frame_tree_cache_matches_parent_ancestor_name_and_tree_contains_with_duplicates_and_cycles()
    {
        let mut parent_named = sample_node("p-named", "group", "Fallback Group", vec![], None);
        parent_named.parent = Some("cycle-a".into());

        let mut unnamed_path_parent = sample_node("unnamed", "group", "   ", vec![0, 1], None);
        unnamed_path_parent.parent = Some("p-named".into());

        let mut child_with_unnamed_path_and_parent =
            sample_node("dup-id", "button", "First Dup", vec![0, 1, 0], None);
        child_with_unnamed_path_and_parent.parent = Some("p-named".into());

        let mut cycle_a = sample_node("cycle-a", "group", "", vec![], None);
        cycle_a.parent = Some("cycle-b".into());
        let mut cycle_b = sample_node("cycle-b", "group", "", vec![], None);
        cycle_b.parent = Some("cycle-a".into());

        let mut second_dup = sample_node("dup-id", "button", "Second Dup", vec![0, 2, 0], None);
        second_dup.parent = Some("cycle-a".into());

        let nodes = vec![
            sample_node("root", "window", "Main Window", vec![0], None),
            unnamed_path_parent,
            child_with_unnamed_path_and_parent,
            sample_node("branch2", "group", "Second Branch", vec![0, 2], None),
            second_dup,
            parent_named,
            cycle_a,
            cycle_b,
            sample_node("self-parent", "group", "Self", vec![], None),
        ];
        let mut nodes = nodes;
        nodes[8].parent = Some("self-parent".into());

        let obs = sample_observation("obs-edge", 1, nodes);
        let mut cache = FrameTreeCache::default();
        cache.ensure_observation(&obs);

        // Exact parity with parent_ancestor_name for every node index.
        for idx in 0..obs.nodes.len() {
            assert_eq!(
                cache.parent_ancestor_name(&obs.nodes, idx),
                parent_ancestor_name(&obs.nodes, idx),
                "parent_ancestor_name mismatch at idx={idx}"
            );
        }

        // Exact parity with tree_contains_node_id for every node ID, including duplicates and cycles.
        let expected_tree = build_tree(&obs.nodes);
        for target_id in [
            "root",
            "dup-id",
            "cycle-a",
            "cycle-b",
            "self-parent",
            "missing",
        ] {
            let (visible, picked_ancestors) =
                cache.ensure_visible_tree_and_picked_ancestors(&obs, "", Some(target_id));
            assert_eq!(visible, expected_tree.as_slice());
            assert_picked_ancestors_parity(visible, &obs.nodes, target_id, picked_ancestors);
        }
    }

    #[test]
    fn benchmark_2000_node_tree_cached_vs_uncached() {
        use std::time::Instant;

        // Build a synthetic 2,000-node hierarchical accessibility tree (40 groups x 50 nodes).
        let mut nodes = Vec::with_capacity(2000);
        nodes.push(sample_node(
            "root",
            "window",
            "Synthetic Window",
            vec![0],
            Some(Bounds {
                x: 0.0,
                y: 0.0,
                width: 1000.0,
                height: 800.0,
            }),
        ));
        for g in 0..40u32 {
            nodes.push(sample_node(
                &format!("group-{g}"),
                "group",
                &format!("Section {g}"),
                vec![0, g],
                None,
            ));
            for c in 0..49u32 {
                if nodes.len() >= 2000 {
                    break;
                }
                nodes.push(sample_node(
                    &format!("node-{g}-{c}"),
                    "button",
                    &format!("Action {g}-{c}"),
                    vec![0, g, c],
                    None,
                ));
            }
        }
        assert_eq!(nodes.len(), 2000);
        let obs = sample_observation("obs-2000", 1, nodes);
        let picked_id = "node-39-40";
        let frames = 20;

        fn walk_uncached(items: &[TreeItem], nodes: &[Node], picked_id: &str) -> usize {
            let mut hits = 0;
            for item in items {
                if !item.children.is_empty() {
                    if tree_contains_node_id(item, nodes, picked_id) {
                        hits += 1;
                    }
                    hits += walk_uncached(&item.children, nodes, picked_id);
                }
            }
            hits
        }

        fn walk_cached(items: &[TreeItem], picked_ancestors: &HashSet<usize>) -> usize {
            let mut hits = 0;
            for item in items {
                if !item.children.is_empty() {
                    if picked_ancestors.contains(&item.node_index) {
                        hits += 1;
                    }
                    hits += walk_cached(&item.children, picked_ancestors);
                }
            }
            hits
        }

        // Baseline: uncached per-frame Observation clone + build_tree + filter_tree + scans + recursive tree_contains_node_id.
        let baseline_start = Instant::now();
        let mut baseline_hits = 0usize;
        for _ in 0..frames {
            let cloned = obs.clone();
            let _overlay = has_overlay_geometry(&cloned);
            let picked_idx = cloned.nodes.iter().position(|n| n.id == picked_id).unwrap();
            let _ancestor = parent_ancestor_name(&cloned.nodes, picked_idx);
            let full = build_tree(&cloned.nodes);
            let visible = filter_tree(&full, &cloned.nodes, "");
            baseline_hits += walk_uncached(&visible, &cloned.nodes, picked_id);
        }
        let baseline_elapsed = baseline_start.elapsed();

        // Cached: warm once, then render `frames` static repaints with zero Observation clones and zero tree rebuilds.
        let mut cache = FrameTreeCache::default();
        let _ = cache.ensure_visible_tree_and_picked_ancestors(&obs, "", Some(picked_id));
        let cached_start = Instant::now();
        let mut cached_hits = 0usize;
        for _ in 0..frames {
            cache.ensure_observation(&obs);
            let _overlay = cache.overlay_ready();
            let picked_idx = cache.node_index_by_id(picked_id).unwrap();
            let _ancestor = cache.parent_ancestor_name(&obs.nodes, picked_idx);
            let (visible, picked_ancestors) =
                cache.ensure_visible_tree_and_picked_ancestors(&obs, "", Some(picked_id));
            cached_hits += walk_cached(visible, picked_ancestors);
        }
        let cached_elapsed = cached_start.elapsed();

        assert_eq!(baseline_hits, cached_hits);
        assert_eq!(cache.tree_builds(), 1);
        assert_eq!(cache.filter_builds(), 0);
        assert_eq!(cache.picked_ancestor_builds(), 1);

        eprintln!(
            "2000-node static repaint ({frames} frames): baseline={:?} ({:.2}ms/frame), cached={:?} ({:.4}ms/frame), speedup={:.1}x",
            baseline_elapsed,
            baseline_elapsed.as_secs_f64() * 1000.0 / frames as f64,
            cached_elapsed,
            cached_elapsed.as_secs_f64() * 1000.0 / frames as f64,
            baseline_elapsed.as_secs_f64() / cached_elapsed.as_secs_f64().max(1e-9),
        );
        assert!(
            cached_elapsed < baseline_elapsed,
            "expected cached path ({cached_elapsed:?}) to be faster than baseline ({baseline_elapsed:?})"
        );
    }
}
