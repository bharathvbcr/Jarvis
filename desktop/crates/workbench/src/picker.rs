//! Coordinate mapping, bounding-box hit-testing, and hierarchical accessibility
//! tree construction for visual element picking on captured screenshots.

use crate::model::{Bounds, Node, Observation, Screenshot, Window};
use eframe::egui;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::Arc;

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

fn filter_tree_normalized(items: &[TreeItem], nodes: &[Node], query_lower: &str) -> Vec<TreeItem> {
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
        .filter_map(|item| filter_item(item, nodes, query_lower))
        .collect()
}

/// Filters a tree by `query`, keeping any node that matches or has a matching descendant.
pub fn filter_tree(items: &[TreeItem], nodes: &[Node], query: &str) -> Vec<TreeItem> {
    let q = query.trim().to_lowercase();
    if q.is_empty() {
        return items.to_vec();
    }
    filter_tree_normalized(items, nodes, &q)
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

struct FilteredTreeCache {
    observation_id: String,
    query_lower: String,
    items: Vec<TreeItem>,
}

struct PickedAncestorsCache {
    observation_id: String,
    picked_node_id: String,
    ancestors: HashSet<usize>,
}

struct ObservedFrameEntry {
    observation: Arc<Observation>,
    observation_id: String,
    full_tree: Vec<TreeItem>,
    parent_of: Vec<Option<usize>>,
    node_index_by_id: HashMap<String, usize>,
    duplicate_node_indices: HashMap<String, Vec<usize>>,
    by_path: HashMap<Vec<u32>, usize>,
    by_non_empty_id: HashMap<String, usize>,
    overlay_ready: bool,
    filtered_cache: Option<FilteredTreeCache>,
    picked_ancestors_cache: Option<PickedAncestorsCache>,
}

impl ObservedFrameEntry {
    fn build(observation: Arc<Observation>) -> Self {
        let nodes = &observation.nodes;
        let mut by_path: HashMap<Vec<u32>, usize> = HashMap::with_capacity(nodes.len());
        let mut by_non_empty_id: HashMap<String, usize> = HashMap::with_capacity(nodes.len());
        let mut node_index_by_id: HashMap<String, usize> = HashMap::with_capacity(nodes.len());
        let mut duplicate_node_indices: HashMap<String, Vec<usize>> = HashMap::new();

        for (idx, node) in nodes.iter().enumerate() {
            if !node.native_path.is_empty() && !by_path.contains_key(node.native_path.as_slice()) {
                by_path.insert(node.native_path.clone(), idx);
            }
            if !node.id.is_empty() && !by_non_empty_id.contains_key(node.id.as_str()) {
                by_non_empty_id.insert(node.id.clone(), idx);
            }
            if let Some(&first_idx) = node_index_by_id.get(node.id.as_str()) {
                let _ = first_idx;
                duplicate_node_indices
                    .entry(node.id.clone())
                    .or_default()
                    .push(idx);
            } else {
                node_index_by_id.insert(node.id.clone(), idx);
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
                && let Some(&p) = by_non_empty_id.get(parent_id)
                && p != idx
            {
                found = Some(p);
            }
            parent_of[idx] = found;
        }

        break_parent_cycles(&mut parent_of);
        let full_tree = assemble_tree(&parent_of);
        let overlay_ready = has_overlay_geometry(&observation);
        let observation_id = observation.observation_id.clone();

        Self {
            observation,
            observation_id,
            full_tree,
            parent_of,
            node_index_by_id,
            duplicate_node_indices,
            by_path,
            by_non_empty_id,
            overlay_ready,
            filtered_cache: None,
            picked_ancestors_cache: None,
        }
    }

    fn parent_ancestor_name(&self, nodes: &[Node], node_index: usize) -> String {
        let Some(node) = nodes.get(node_index) else {
            return String::new();
        };

        if node.native_path.len() > 1 {
            for prefix_len in (1..node.native_path.len()).rev() {
                if let Some(&p) = self.by_path.get(&node.native_path[..prefix_len])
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
            let Some(&p) = self.by_non_empty_id.get(parent_id) else {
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

    fn compute_picked_ancestors(&self, picked_node_id: &str) -> HashSet<usize> {
        let mut ancestors = HashSet::new();
        let mut mark_upward = |start: usize| {
            let mut cur = Some(start);
            while let Some(idx) = cur {
                if !ancestors.insert(idx) {
                    break;
                }
                cur = self.parent_of.get(idx).copied().flatten();
            }
        };

        if let Some(&first_idx) = self.node_index_by_id.get(picked_node_id) {
            mark_upward(first_idx);
        }
        if let Some(extras) = self.duplicate_node_indices.get(picked_node_id) {
            for &idx in extras {
                mark_upward(idx);
            }
        }
        ancestors
    }
}

/// Derived per-observation accessibility tree, lookup indexes, filtered slice,
/// and picked-ancestor cache keyed safely by `(Arc::ptr_eq, observation_id)`.
#[derive(Default)]
pub struct ObservedFrameCache {
    entry: Option<ObservedFrameEntry>,
    empty_ancestors: HashSet<usize>,
    tree_builds: usize,
    filter_builds: usize,
    picked_ancestor_builds: usize,
}

impl ObservedFrameCache {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn clear(&mut self) {
        self.entry = None;
    }

    pub fn is_empty(&self) -> bool {
        self.entry.is_none()
    }

    pub fn ensure(&mut self, observation: &Arc<Observation>) {
        let matches = self.entry.as_ref().is_some_and(|entry| {
            Arc::ptr_eq(&entry.observation, observation)
                && entry.observation_id == observation.observation_id
        });
        if matches {
            return;
        }
        self.entry = Some(ObservedFrameEntry::build(Arc::clone(observation)));
        self.tree_builds += 1;
    }

    pub fn overlay_ready(&self) -> bool {
        self.entry.as_ref().is_some_and(|entry| entry.overlay_ready)
    }

    pub fn node_index_by_id(&self, id: &str) -> Option<usize> {
        self.entry
            .as_ref()
            .and_then(|entry| entry.node_index_by_id.get(id).copied())
    }

    pub fn parent_ancestor_name(&self, nodes: &[Node], node_index: usize) -> String {
        match &self.entry {
            Some(entry) => entry.parent_ancestor_name(nodes, node_index),
            None => parent_ancestor_name(nodes, node_index),
        }
    }

    pub fn visible_tree(&mut self, observation: &Arc<Observation>, query: &str) -> &[TreeItem] {
        self.ensure(observation);
        let entry = self.entry.as_mut().expect("cache entry ensured");
        let trimmed = query.trim();
        if trimmed.is_empty() {
            return &entry.full_tree;
        }
        let query_lower = trimmed.to_lowercase();
        let needs_rebuild = entry.filtered_cache.as_ref().is_none_or(|cached| {
            cached.observation_id != entry.observation_id || cached.query_lower != query_lower
        });
        if needs_rebuild {
            let items = filter_tree_normalized(&entry.full_tree, &observation.nodes, &query_lower);
            entry.filtered_cache = Some(FilteredTreeCache {
                observation_id: entry.observation_id.clone(),
                query_lower,
                items,
            });
            self.filter_builds += 1;
        }
        entry
            .filtered_cache
            .as_ref()
            .map_or(entry.full_tree.as_slice(), |cached| cached.items.as_slice())
    }

    pub fn picked_ancestors(
        &mut self,
        observation: &Arc<Observation>,
        picked_node_id: Option<&str>,
    ) -> &HashSet<usize> {
        self.ensure(observation);
        let Some(picked_id) = picked_node_id else {
            return &self.empty_ancestors;
        };
        let entry = self.entry.as_mut().expect("cache entry ensured");
        let needs_rebuild = entry.picked_ancestors_cache.as_ref().is_none_or(|cached| {
            cached.observation_id != entry.observation_id || cached.picked_node_id != picked_id
        });
        if needs_rebuild {
            let ancestors = entry.compute_picked_ancestors(picked_id);
            entry.picked_ancestors_cache = Some(PickedAncestorsCache {
                observation_id: entry.observation_id.clone(),
                picked_node_id: picked_id.to_owned(),
                ancestors,
            });
            self.picked_ancestor_builds += 1;
        }
        entry
            .picked_ancestors_cache
            .as_ref()
            .map_or(&self.empty_ancestors, |cached| &cached.ancestors)
    }

    pub fn tree_view(
        &mut self,
        observation: &Arc<Observation>,
        query: &str,
        picked_node_id: Option<&str>,
    ) -> (&[TreeItem], &HashSet<usize>) {
        self.ensure(observation);
        let entry = self.entry.as_mut().expect("cache entry ensured");
        let trimmed = query.trim();
        let use_filtered = if trimmed.is_empty() {
            false
        } else {
            let query_lower = trimmed.to_lowercase();
            let needs_rebuild = entry.filtered_cache.as_ref().is_none_or(|cached| {
                cached.observation_id != entry.observation_id || cached.query_lower != query_lower
            });
            if needs_rebuild {
                let items =
                    filter_tree_normalized(&entry.full_tree, &observation.nodes, &query_lower);
                entry.filtered_cache = Some(FilteredTreeCache {
                    observation_id: entry.observation_id.clone(),
                    query_lower,
                    items,
                });
                self.filter_builds += 1;
            }
            true
        };

        let has_picked = if let Some(picked_id) = picked_node_id {
            let needs_rebuild = entry.picked_ancestors_cache.as_ref().is_none_or(|cached| {
                cached.observation_id != entry.observation_id || cached.picked_node_id != picked_id
            });
            if needs_rebuild {
                let ancestors = entry.compute_picked_ancestors(picked_id);
                entry.picked_ancestors_cache = Some(PickedAncestorsCache {
                    observation_id: entry.observation_id.clone(),
                    picked_node_id: picked_id.to_owned(),
                    ancestors,
                });
                self.picked_ancestor_builds += 1;
            }
            true
        } else {
            false
        };

        let entry = self.entry.as_ref().expect("cache entry ensured");
        let visible = if use_filtered {
            entry
                .filtered_cache
                .as_ref()
                .map_or(entry.full_tree.as_slice(), |cached| cached.items.as_slice())
        } else {
            entry.full_tree.as_slice()
        };
        let ancestors = if has_picked {
            entry
                .picked_ancestors_cache
                .as_ref()
                .map_or(&self.empty_ancestors, |cached| &cached.ancestors)
        } else {
            &self.empty_ancestors
        };
        (visible, ancestors)
    }

    pub fn tree_build_count(&self) -> usize {
        self.tree_builds
    }

    pub fn filter_build_count(&self) -> usize {
        self.filter_builds
    }

    pub fn picked_ancestor_build_count(&self) -> usize {
        self.picked_ancestor_builds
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

    fn sample_observation(id: &str, nodes: Vec<Node>) -> Arc<Observation> {
        Arc::new(Observation {
            observation_id: id.into(),
            epoch: 1,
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
                    width: 800.0,
                    height: 600.0,
                }),
                scale: Some(1.0),
            },
            nodes,
            screenshot: Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 800,
                height: 600,
            },
        })
    }

    #[test]
    fn frame_cache_reuses_entries_and_invalidates_on_arc_ptr_change_with_same_id() {
        let obs1 = sample_observation(
            "obs-same",
            vec![
                sample_node("root", "window", "Bank App", vec![0], None),
                sample_node("form", "group", "Member Lookup", vec![0, 1], None),
                sample_node("search", "button", "Search", vec![0, 1, 0], None),
            ],
        );

        let mut cache = ObservedFrameCache::new();
        assert!(cache.is_empty());

        // First call builds the base tree; empty query borrows full_tree with zero filter builds.
        let obs1_clone = Arc::clone(&obs1);
        let (visible, ancestors) = cache.tree_view(&obs1_clone, "", None);
        assert_eq!(visible.len(), 1);
        assert!(ancestors.is_empty());
        assert_eq!(cache.tree_build_count(), 1);
        assert_eq!(cache.filter_build_count(), 0);
        assert_eq!(cache.picked_ancestor_build_count(), 0);

        // Repeated calls with same Arc + query + picked_id reuse everything.
        let (visible_again, _) = cache.tree_view(&obs1, "   ", None);
        assert_eq!(visible_again.len(), 1);
        assert_eq!(cache.tree_build_count(), 1);
        assert_eq!(cache.filter_build_count(), 0);

        // Changing query builds filtered tree once and reuses it on case/whitespace-equivalent queries.
        let (filtered1, _) = cache.tree_view(&obs1, "Search", Some("search"));
        assert_eq!(filtered1.len(), 1);
        assert_eq!(cache.tree_build_count(), 1);
        assert_eq!(cache.filter_build_count(), 1);
        assert_eq!(cache.picked_ancestor_build_count(), 1);

        let (filtered2, ancestors2) = cache.tree_view(&obs1, "  search  ", Some("search"));
        assert_eq!(filtered2.len(), 1);
        assert!(ancestors2.contains(&0));
        assert!(ancestors2.contains(&1));
        assert!(ancestors2.contains(&2));
        assert_eq!(cache.tree_build_count(), 1);
        assert_eq!(cache.filter_build_count(), 1);
        assert_eq!(cache.picked_ancestor_build_count(), 1);

        // Distinct Arc<Observation> with the SAME observation_id must invalidate via Arc::ptr_eq.
        let obs2 = sample_observation(
            "obs-same",
            vec![
                sample_node("root", "window", "Different Window", vec![0], None),
                sample_node("other", "button", "Other", vec![0, 1], None),
            ],
        );
        assert!(!Arc::ptr_eq(&obs1, &obs2));
        let (visible_new, ancestors_new) = cache.tree_view(&obs2, "", Some("other"));
        assert_eq!(visible_new.len(), 1);
        assert_eq!(visible_new[0].children[0].node_index, 1);
        assert!(ancestors_new.contains(&0));
        assert!(ancestors_new.contains(&1));
        assert_eq!(cache.tree_build_count(), 2);
        assert_eq!(cache.picked_ancestor_build_count(), 2);
        assert_eq!(cache.node_index_by_id("other"), Some(1));
        assert_eq!(cache.node_index_by_id("search"), None);

        cache.clear();
        assert!(cache.is_empty());
    }

    #[test]
    fn frame_cache_parent_ancestor_name_matches_standalone_helper() {
        let mut nodes = vec![
            sample_node("root", "window", "Main Window", vec![0], None),
            sample_node("unnamed-group", "group", "   ", vec![0, 1], None),
            sample_node("leaf-under-unnamed", "button", "Go", vec![0, 1, 0], None),
            sample_node("parent-named", "panel", "Account Details", vec![], None),
            sample_node("parent-unnamed", "group", "", vec![], None),
            sample_node("child-via-parent", "button", "Transfer", vec![], None),
            sample_node("cycle-a", "group", "", vec![], None),
            sample_node("cycle-b", "group", "", vec![], None),
        ];
        nodes[4].parent = Some("parent-named".into());
        nodes[5].parent = Some("parent-unnamed".into());
        nodes[6].parent = Some("cycle-b".into());
        nodes[7].parent = Some("cycle-a".into());

        let obs = sample_observation("obs-ancestors", nodes);
        let mut cache = ObservedFrameCache::new();
        cache.ensure(&obs);

        for idx in 0..=obs.nodes.len() {
            assert_eq!(
                cache.parent_ancestor_name(&obs.nodes, idx),
                parent_ancestor_name(&obs.nodes, idx),
                "mismatch at node_index {idx}"
            );
        }
        assert_eq!(cache.parent_ancestor_name(&obs.nodes, 2), "Main Window");
        assert_eq!(cache.parent_ancestor_name(&obs.nodes, 5), "Account Details");
        assert_eq!(cache.parent_ancestor_name(&obs.nodes, 6), "");
    }

    #[test]
    fn frame_cache_picked_ancestors_matches_tree_contains_node_id_including_duplicates() {
        let nodes = vec![
            sample_node("root", "window", "App", vec![0], None),
            sample_node("left", "group", "Left", vec![0, 0], None),
            sample_node("dup", "button", "Copy A", vec![0, 0, 0], None),
            sample_node("right", "group", "Right", vec![0, 1], None),
            sample_node("dup", "button", "Copy B", vec![0, 1, 0], None),
            sample_node("other", "group", "Other", vec![0, 2], None),
            sample_node("leaf", "button", "Done", vec![0, 2, 0], None),
        ];
        let obs = sample_observation("obs-dups", nodes);
        let mut cache = ObservedFrameCache::new();
        let (tree, ancestors) = cache.tree_view(&obs, "", Some("dup"));
        let tree_snapshot = tree.to_vec();
        let ancestors_snapshot = ancestors.clone();

        fn assert_parity(items: &[TreeItem], nodes: &[Node], ancestors: &HashSet<usize>) {
            for item in items {
                let expected = tree_contains_node_id(item, nodes, "dup");
                let actual = ancestors.contains(&item.node_index);
                assert_eq!(
                    actual, expected,
                    "mismatch at node_index {}",
                    item.node_index
                );
                assert_parity(&item.children, nodes, ancestors);
            }
        }

        assert_parity(&tree_snapshot, &obs.nodes, &ancestors_snapshot);
        assert!(ancestors_snapshot.contains(&0));
        assert!(ancestors_snapshot.contains(&1));
        assert!(ancestors_snapshot.contains(&2));
        assert!(ancestors_snapshot.contains(&3));
        assert!(ancestors_snapshot.contains(&4));
        assert!(!ancestors_snapshot.contains(&5));
        assert!(!ancestors_snapshot.contains(&6));
    }

    fn build_2000_node_observation() -> Arc<Observation> {
        let mut nodes = Vec::with_capacity(2000);
        nodes.push(sample_node(
            "n-0",
            "window",
            "Large Capture",
            vec![0],
            Some(Bounds {
                x: 0.0,
                y: 0.0,
                width: 1200.0,
                height: 900.0,
            }),
        ));
        let mut count = 1usize;
        'outer: for section in 0..20u32 {
            if count >= 2000 {
                break;
            }
            nodes.push(sample_node(
                &format!("n-{count}"),
                "group",
                &format!("Section {section}"),
                vec![0, section],
                Some(Bounds {
                    x: 10.0,
                    y: f64::from(section) * 40.0,
                    width: 1180.0,
                    height: 36.0,
                }),
            ));
            count += 1;
            for row in 0..10u32 {
                if count >= 2000 {
                    break 'outer;
                }
                nodes.push(sample_node(
                    &format!("n-{count}"),
                    "group",
                    &format!("Row {section}-{row}"),
                    vec![0, section, row],
                    None,
                ));
                count += 1;
                for col in 0..9u32 {
                    if count >= 2000 {
                        break 'outer;
                    }
                    nodes.push(sample_node(
                        &format!("n-{count}"),
                        if col % 2 == 0 {
                            "button"
                        } else {
                            "static_text"
                        },
                        &format!("Item {section}-{row}-{col}"),
                        vec![0, section, row, col],
                        None,
                    ));
                    count += 1;
                }
            }
        }
        assert_eq!(nodes.len(), 2000);
        sample_observation("obs-bench-2000", nodes)
    }

    #[test]
    #[ignore = "benchmark helper run with --release --ignored --nocapture"]
    fn bench_2000_node_frame_cache() {
        let obs = build_2000_node_observation();
        let picked_id = obs.nodes[1999].id.as_str();
        let iterations = 60usize;

        fn count_contains_uncached(items: &[TreeItem], nodes: &[Node], picked_id: &str) -> usize {
            let mut hits = 0;
            for item in items {
                if !item.children.is_empty() {
                    if tree_contains_node_id(item, nodes, picked_id) {
                        hits += 1;
                    }
                    hits += count_contains_uncached(&item.children, nodes, picked_id);
                }
            }
            hits
        }

        fn count_contains_cached(items: &[TreeItem], ancestors: &HashSet<usize>) -> usize {
            let mut hits = 0;
            for item in items {
                if !item.children.is_empty() {
                    if ancestors.contains(&item.node_index) {
                        hits += 1;
                    }
                    hits += count_contains_cached(&item.children, ancestors);
                }
            }
            hits
        }

        let start_uncached = std::time::Instant::now();
        let mut uncached_checksum = 0usize;
        for _ in 0..iterations {
            let cloned = (*obs).clone();
            let overlay = has_overlay_geometry(&cloned);
            let idx = cloned.nodes.iter().position(|n| n.id == picked_id).unwrap();
            let ancestor = parent_ancestor_name(&cloned.nodes, idx);
            let full = build_tree(&cloned.nodes);
            let visible = filter_tree(&full, &cloned.nodes, "");
            let hits = count_contains_uncached(&visible, &cloned.nodes, picked_id);
            uncached_checksum += usize::from(overlay) + ancestor.len() + hits;
        }
        let uncached_elapsed = start_uncached.elapsed();

        let mut cache = ObservedFrameCache::new();
        let start_cached = std::time::Instant::now();
        let mut cached_checksum = 0usize;
        for _ in 0..iterations {
            let shared = Arc::clone(&obs);
            cache.ensure(&shared);
            let overlay = cache.overlay_ready();
            let idx = cache.node_index_by_id(picked_id).unwrap();
            let ancestor = cache.parent_ancestor_name(&shared.nodes, idx);
            let (visible, ancestors) = cache.tree_view(&shared, "", Some(picked_id));
            let hits = count_contains_cached(visible, ancestors);
            cached_checksum += usize::from(overlay) + ancestor.len() + hits;
        }
        let cached_elapsed = start_cached.elapsed();

        assert_eq!(uncached_checksum, cached_checksum);
        assert_eq!(cache.tree_build_count(), 1);
        assert_eq!(cache.filter_build_count(), 0);
        assert_eq!(cache.picked_ancestor_build_count(), 1);

        let speedup = uncached_elapsed.as_secs_f64() / cached_elapsed.as_secs_f64().max(1e-9);
        println!(
            "2000-node x {iterations} frames: uncached={:?} ({:.2} ms/frame) vs cached={:?} ({:.3} ms/frame), speedup={:.1}x",
            uncached_elapsed,
            uncached_elapsed.as_secs_f64() * 1000.0 / iterations as f64,
            cached_elapsed,
            cached_elapsed.as_secs_f64() * 1000.0 / iterations as f64,
            speedup,
        );
    }
}
