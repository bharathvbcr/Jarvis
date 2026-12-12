//! Coordinate mapping, bounding-box hit-testing, and hierarchical accessibility
//! tree construction for visual element picking on captured screenshots.

use crate::model::{Bounds, Node, Observation, Screenshot, Window};
use eframe::egui;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::ops::Range;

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

/// Compact pre-lowercased search index storing all 5 searchable fields
/// (`id`, `role`, `name`, `identifier`, `value`) for every node in a single
/// contiguous `String` buffer. Built lazily on the first non-empty search query.
#[derive(Debug, Default)]
struct SearchIndex {
    blob: String,
    offsets: Vec<[usize; 6]>,
}

fn push_lowercased(buf: &mut String, s: &str) {
    if s.is_ascii() {
        buf.reserve(s.len());
        for b in s.bytes() {
            buf.push(b.to_ascii_lowercase() as char);
        }
    } else {
        buf.push_str(&s.to_lowercase());
    }
}

impl SearchIndex {
    fn build(nodes: &[Node]) -> Self {
        let approx_bytes: usize = nodes
            .iter()
            .map(|n| {
                n.id.len()
                    + n.role.len()
                    + n.name.len()
                    + n.identifier.as_deref().map_or(0, str::len)
                    + n.value.as_deref().map_or(0, str::len)
            })
            .sum();
        let mut blob = String::with_capacity(approx_bytes);
        let mut offsets = Vec::with_capacity(nodes.len());
        for node in nodes {
            let o0 = blob.len();
            push_lowercased(&mut blob, &node.id);
            let o1 = blob.len();
            push_lowercased(&mut blob, &node.role);
            let o2 = blob.len();
            push_lowercased(&mut blob, &node.name);
            let o3 = blob.len();
            if let Some(identifier) = node.identifier.as_deref() {
                push_lowercased(&mut blob, identifier);
            }
            let o4 = blob.len();
            if let Some(value) = node.value.as_deref() {
                push_lowercased(&mut blob, value);
            }
            let o5 = blob.len();
            offsets.push([o0, o1, o2, o3, o4, o5]);
        }
        Self { blob, offsets }
    }

    fn matches(&self, node_index: usize, query_lower: &str) -> bool {
        if query_lower.is_empty() {
            return true;
        }
        let Some(o) = self.offsets.get(node_index) else {
            return false;
        };
        let blob = self.blob.as_str();
        blob[o[0]..o[1]].contains(query_lower)
            || blob[o[1]..o[2]].contains(query_lower)
            || blob[o[2]..o[3]].contains(query_lower)
            || blob[o[3]..o[4]].contains(query_lower)
            || blob[o[4]..o[5]].contains(query_lower)
    }
}

/// Flat arena representation of an `Observation`'s accessibility tree with cached
/// child ranges, O(1) ID/ancestor lookups, lazy pre-lowercased search indexing,
/// and dense boolean masks for visibility and picked-node ancestry.
#[derive(Debug)]
pub struct FlatTreeArena {
    observation_id: String,
    epoch: u64,
    node_count: usize,
    parent_of: Vec<Option<usize>>,
    children_pool: Vec<usize>,
    child_ranges: Vec<Range<usize>>,
    roots: Vec<usize>,
    post_order: Vec<usize>,
    node_index_by_id: HashMap<String, usize>,
    duplicate_node_ids: HashMap<String, Vec<usize>>,
    overlay_ready: bool,
    ancestor_name_of: Vec<Option<usize>>,
    search_index: Option<SearchIndex>,
    visible_query: Option<String>,
    visible_mask: Vec<bool>,
    has_visible_roots: bool,
    picked_ancestors_key: Option<String>,
    picked_ancestors: Vec<bool>,
}

impl FlatTreeArena {
    /// Builds a `FlatTreeArena` for `observation`, preserving exact root/child
    /// ordering, cycle-breaking rules, and `native_path` ancestor precedence.
    pub fn from_observation(observation: &Observation) -> Self {
        let nodes = &observation.nodes;
        let n = nodes.len();

        let mut by_path: BTreeMap<&[u32], usize> = BTreeMap::new();
        let mut by_id: HashMap<&str, usize> = HashMap::new();
        let mut node_index_by_id: HashMap<String, usize> = HashMap::with_capacity(n);
        let mut duplicate_node_ids: HashMap<String, Vec<usize>> = HashMap::new();

        for (idx, node) in nodes.iter().enumerate() {
            if !node.native_path.is_empty() {
                by_path.entry(node.native_path.as_slice()).or_insert(idx);
            }
            if !node.id.is_empty() {
                by_id.entry(node.id.as_str()).or_insert(idx);
            }
            if let Some(_existing) = node_index_by_id.get(&node.id) {
                duplicate_node_ids
                    .entry(node.id.clone())
                    .or_default()
                    .push(idx);
            } else {
                node_index_by_id.insert(node.id.clone(), idx);
            }
        }

        let mut parent_of: Vec<Option<usize>> = vec![None; n];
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

        // Break any accidental cycles (e.g. malformed parent IDs) in the exact
        // same 0..n order as `build_tree`, using a reusable stamp vector.
        let mut visit_stamp: Vec<u32> = vec![0; n];
        let mut stamp: u32 = 0;
        for idx in 0..n {
            stamp = stamp.wrapping_add(1);
            if stamp == 0 {
                visit_stamp.fill(0);
                stamp = 1;
            }
            let mut cur = parent_of[idx];
            while let Some(p) = cur {
                if p == idx || visit_stamp[p] == stamp {
                    parent_of[idx] = None;
                    break;
                }
                visit_stamp[p] = stamp;
                cur = parent_of[p];
            }
        }

        // Precompute nearest named ancestor index per node with exact
        // `parent_ancestor_name` semantics (`native_path` prefixes first,
        // then `Node.parent` chain with cycle protection).
        let mut ancestor_name_of: Vec<Option<usize>> = vec![None; n];
        for (idx, node) in nodes.iter().enumerate() {
            let mut resolved = None;
            if node.native_path.len() > 1 {
                for prefix_len in (1..node.native_path.len()).rev() {
                    if let Some(&p) = by_path.get(&node.native_path[..prefix_len])
                        && p != idx
                        && !nodes[p].name.trim().is_empty()
                    {
                        resolved = Some(p);
                        break;
                    }
                }
            }
            if resolved.is_none() {
                stamp = stamp.wrapping_add(1);
                if stamp == 0 {
                    visit_stamp.fill(0);
                    stamp = 1;
                }
                let mut cur = node.parent.as_deref();
                while let Some(parent_id) = cur {
                    let Some(&p) = by_id.get(parent_id) else {
                        break;
                    };
                    if p == idx || visit_stamp[p] == stamp {
                        break;
                    }
                    visit_stamp[p] = stamp;
                    if !nodes[p].name.trim().is_empty() {
                        resolved = Some(p);
                        break;
                    }
                    cur = nodes[p].parent.as_deref();
                }
            }
            ancestor_name_of[idx] = resolved;
        }

        // Build CSR flattened child ranges in two passes.
        let mut counts = vec![0usize; n];
        let mut roots = Vec::new();
        let mut total_children = 0usize;
        for (idx, parent) in parent_of.iter().enumerate() {
            match parent {
                Some(p) => {
                    counts[*p] += 1;
                    total_children += 1;
                }
                None => roots.push(idx),
            }
        }

        let mut child_ranges = Vec::with_capacity(n);
        let mut offsets = Vec::with_capacity(n);
        let mut cursor = 0usize;
        for count in counts {
            offsets.push(cursor);
            child_ranges.push(cursor..cursor + count);
            cursor += count;
        }

        let mut children_pool = vec![0usize; total_children];
        for (idx, parent) in parent_of.iter().enumerate() {
            if let Some(p) = parent {
                let pos = offsets[*p];
                children_pool[pos] = idx;
                offsets[*p] = pos + 1;
            }
        }

        // Compute iterative post-order traversal once for non-recursive bottom-up passes.
        let mut post_order = Vec::with_capacity(n);
        let mut stack: Vec<(usize, bool)> = Vec::with_capacity(n.min(64));
        for &root in roots.iter().rev() {
            stack.push((root, false));
        }
        while let Some((idx, expanded)) = stack.pop() {
            if expanded {
                post_order.push(idx);
            } else {
                stack.push((idx, true));
                let range = child_ranges[idx].clone();
                for &child in children_pool[range].iter().rev() {
                    stack.push((child, false));
                }
            }
        }

        let overlay_ready = has_overlay_geometry(observation);

        Self {
            observation_id: observation.observation_id.clone(),
            epoch: observation.epoch,
            node_count: n,
            parent_of,
            children_pool,
            child_ranges,
            roots,
            post_order,
            node_index_by_id,
            duplicate_node_ids,
            overlay_ready,
            ancestor_name_of,
            search_index: None,
            visible_query: None,
            visible_mask: Vec::new(),
            has_visible_roots: false,
            picked_ancestors_key: None,
            picked_ancestors: vec![false; n],
        }
    }

    /// Returns true if this arena was built for the same `(observation_id, epoch, node_count)`.
    pub fn matches_observation(&self, observation: &Observation) -> bool {
        self.observation_id == observation.observation_id
            && self.epoch == observation.epoch
            && self.node_count == observation.nodes.len()
    }

    pub fn overlay_ready(&self) -> bool {
        self.overlay_ready
    }

    pub fn roots(&self) -> &[usize] {
        &self.roots
    }

    pub fn children(&self, node_index: usize) -> &[usize] {
        match self.child_ranges.get(node_index) {
            Some(range) => &self.children_pool[range.clone()],
            None => &[],
        }
    }

    pub fn parent_of(&self, node_index: usize) -> Option<usize> {
        self.parent_of.get(node_index).copied().flatten()
    }

    pub fn node_index_by_id(&self, id: &str) -> Option<usize> {
        self.node_index_by_id.get(id).copied()
    }

    /// Returns the trimmed name of the nearest named ancestor for `node_index`
    /// in O(1) time without rebuilding lookup maps or allocating a `String`.
    pub fn ancestor_name<'a>(&self, nodes: &'a [Node], node_index: usize) -> &'a str {
        self.ancestor_name_of
            .get(node_index)
            .copied()
            .flatten()
            .and_then(|ancestor_idx| nodes.get(ancestor_idx))
            .map(|n| n.name.trim())
            .unwrap_or("")
    }

    /// Updates `visible_mask` for `query`, lazily building the pre-lowercased
    /// search index on the first non-empty query. Returns whether search is active.
    pub fn update_search(&mut self, nodes: &[Node], query: &str) -> bool {
        let trimmed = query.trim();
        if trimmed.is_empty() {
            return false;
        }

        // Fast zero-allocation cache hit path for ASCII queries.
        if let Some(cached) = self.visible_query.as_deref()
            && trimmed.is_ascii()
            && cached.is_ascii()
            && cached.eq_ignore_ascii_case(trimmed)
        {
            return true;
        }

        let query_lower = trimmed.to_lowercase();
        if self.visible_query.as_deref() == Some(query_lower.as_str()) {
            return true;
        }

        let search_index = self
            .search_index
            .get_or_insert_with(|| SearchIndex::build(nodes));

        if self.visible_mask.len() != self.node_count {
            self.visible_mask.resize(self.node_count, false);
        }

        for &idx in &self.post_order {
            let self_matches = search_index.matches(idx, &query_lower);
            let range = self.child_ranges[idx].clone();
            let child_visible = self.children_pool[range]
                .iter()
                .any(|&c| self.visible_mask[c]);
            self.visible_mask[idx] = self_matches || child_visible;
        }

        self.has_visible_roots = self.roots.iter().any(|&r| self.visible_mask[r]);
        self.visible_query = Some(query_lower);
        true
    }

    pub fn is_visible(&self, node_index: usize) -> bool {
        self.visible_mask.get(node_index).copied().unwrap_or(false)
    }

    pub fn has_visible_nodes(&self, search_active: bool) -> bool {
        if search_active {
            self.has_visible_roots
        } else {
            !self.roots.is_empty()
        }
    }

    pub fn visible_mask(&self) -> &[bool] {
        &self.visible_mask
    }

    /// Updates `picked_ancestors` in O(D) time by walking `parent_of` upward
    /// from every node matching `picked_node_id`.
    pub fn update_picked_ancestors(&mut self, picked_node_id: Option<&str>) {
        if self.picked_ancestors_key.as_deref() == picked_node_id {
            return;
        }

        self.picked_ancestors.fill(false);

        if let Some(id) = picked_node_id {
            let mark_chain = |start: usize, parent_of: &[Option<usize>], mask: &mut [bool]| {
                let mut cur = Some(start);
                while let Some(idx) = cur {
                    if mask[idx] {
                        break;
                    }
                    mask[idx] = true;
                    cur = parent_of[idx];
                }
            };

            if let Some(&first_idx) = self.node_index_by_id.get(id) {
                mark_chain(first_idx, &self.parent_of, &mut self.picked_ancestors);
            }
            if let Some(dups) = self.duplicate_node_ids.get(id) {
                for &dup_idx in dups {
                    mark_chain(dup_idx, &self.parent_of, &mut self.picked_ancestors);
                }
            }
        }

        self.picked_ancestors_key = picked_node_id.map(str::to_owned);
    }

    pub fn is_picked_ancestor(&self, node_index: usize) -> bool {
        self.picked_ancestors
            .get(node_index)
            .copied()
            .unwrap_or(false)
    }

    pub fn picked_ancestors(&self) -> &[bool] {
        &self.picked_ancestors
    }

    #[cfg(test)]
    pub(crate) fn has_search_index(&self) -> bool {
        self.search_index.is_some()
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

    fn observation_with_nodes(id: &str, epoch: u64, nodes: Vec<Node>) -> Observation {
        Observation {
            observation_id: id.into(),
            epoch,
            complete: true,
            truncated_reason: String::new(),
            window: Window {
                pid: 1,
                window_id: 1,
                title: "Test App".into(),
                foreground: true,
                bounds: Some(Bounds {
                    x: 0.0,
                    y: 0.0,
                    width: 1200.0,
                    height: 800.0,
                }),
                scale: Some(2.0),
            },
            nodes,
            screenshot: Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 2400,
                height: 1600,
            },
        }
    }

    fn arena_to_tree_items(arena: &FlatTreeArena, search_active: bool) -> Vec<TreeItem> {
        fn build_item(arena: &FlatTreeArena, idx: usize, search_active: bool) -> TreeItem {
            let children = arena
                .children(idx)
                .iter()
                .copied()
                .filter(|&c| !search_active || arena.is_visible(c))
                .map(|c| build_item(arena, c, search_active))
                .collect();
            TreeItem {
                node_index: idx,
                children,
            }
        }
        arena
            .roots()
            .iter()
            .copied()
            .filter(|&r| !search_active || arena.is_visible(r))
            .map(|r| build_item(arena, r, search_active))
            .collect()
    }

    #[test]
    fn flat_arena_matches_build_tree_filter_tree_ancestors_and_picked() {
        let mut nodes = vec![
            sample_node("root", "window", "Bank App", vec![0], None),
            sample_node("unnamed_panel", "group", "   ", vec![0, 1], None),
            sample_node("form", "group", "Member Lookup", vec![0, 1, 0], None),
            sample_node("search", "button", "Search", vec![0, 1, 0, 1], None),
            sample_node("cancel", "button", "Cancel", vec![0, 2], None),
            // Fallback via Node.parent when native_path has no prefix match.
            sample_node("orphan_child", "text", "Balance", vec![9, 9], None),
            // Cycle via Node.parent should be broken identically to build_tree.
            sample_node("cyc_a", "group", "Cycle A", vec![], None),
            sample_node("cyc_b", "group", "Cycle B", vec![], None),
            // Duplicate ID node under another branch.
            sample_node("search", "button", "Secondary Search", vec![0, 2, 0], None),
        ];
        nodes[3].identifier = Some("btn-search".into());
        nodes[3].value = Some("Go".into());
        nodes[5].parent = Some("form".into());
        nodes[6].parent = Some("cyc_b".into());
        nodes[7].parent = Some("cyc_a".into());
        // Give unnamed_panel a Node.parent that differs from native_path [0] to test precedence.
        nodes[1].parent = Some("cancel".into());

        let obs = observation_with_nodes("obs-eq", 7, nodes);
        let mut arena = FlatTreeArena::from_observation(&obs);

        // Search index is built lazily — must be None before any non-empty query.
        assert!(!arena.has_search_index());
        assert!(!arena.update_search(&obs.nodes, ""));
        assert!(!arena.update_search(&obs.nodes, "   "));
        assert!(!arena.has_search_index());

        // Exact equivalence with build_tree.
        let legacy_tree = build_tree(&obs.nodes);
        assert_eq!(arena_to_tree_items(&arena, false), legacy_tree);

        // Exact equivalence with parent_ancestor_name for every node.
        for idx in 0..obs.nodes.len() {
            assert_eq!(
                arena.ancestor_name(&obs.nodes, idx),
                parent_ancestor_name(&obs.nodes, idx),
                "ancestor_name mismatch at node index {idx}"
            );
        }
        // Out-of-bounds index returns empty string.
        assert_eq!(arena.ancestor_name(&obs.nodes, obs.nodes.len() + 5), "");

        // Exact equivalence with filter_tree across queries matching different fields.
        for query in [
            "search",
            "BTN-SEARCH",
            "go",
            "balance",
            "cycle",
            "nonexistent",
            "  Member  ",
        ] {
            let search_active = arena.update_search(&obs.nodes, query);
            assert!(search_active);
            assert!(arena.has_search_index());
            let legacy_filtered = filter_tree(&legacy_tree, &obs.nodes, query);
            let arena_filtered = arena_to_tree_items(&arena, search_active);
            assert_eq!(
                arena_filtered, legacy_filtered,
                "filtered tree mismatch for query {query:?}"
            );
            assert_eq!(
                arena.has_visible_nodes(search_active),
                !legacy_filtered.is_empty()
            );
        }

        // Exact equivalence with tree_contains_node_id for every node ID (including duplicates and missing).
        fn assert_picked_equiv(
            items: &[TreeItem],
            nodes: &[Node],
            arena: &FlatTreeArena,
            target_id: &str,
        ) {
            for item in items {
                assert_eq!(
                    arena.is_picked_ancestor(item.node_index),
                    tree_contains_node_id(item, nodes, target_id),
                    "picked_ancestors mismatch at idx {} for target_id {target_id:?}",
                    item.node_index
                );
                assert_picked_equiv(&item.children, nodes, arena, target_id);
            }
        }

        for target_id in ["search", "form", "orphan_child", "cyc_a", "missing_id"] {
            arena.update_picked_ancestors(Some(target_id));
            assert_picked_equiv(&legacy_tree, &obs.nodes, &arena, target_id);
        }
        arena.update_picked_ancestors(None);
        assert!(arena.picked_ancestors().iter().all(|&v| !v));

        // Cache key validation.
        assert!(arena.matches_observation(&obs));
        let mut diff_epoch = obs.clone();
        diff_epoch.epoch += 1;
        assert!(!arena.matches_observation(&diff_epoch));
        let mut diff_id = obs.clone();
        diff_id.observation_id = "obs-other".into();
        assert!(!arena.matches_observation(&diff_id));
        let mut diff_len = obs.clone();
        diff_len.nodes.pop();
        assert!(!arena.matches_observation(&diff_len));
    }

    fn synthetic_observation(node_count: usize) -> Observation {
        let mut nodes = Vec::with_capacity(node_count);
        nodes.push(sample_node(
            "n-0",
            "window",
            "Workbench Window",
            vec![0],
            Some(Bounds {
                x: 0.0,
                y: 0.0,
                width: 1200.0,
                height: 800.0,
            }),
        ));
        // Build a realistic 4-level tree with ~2,000 nodes.
        let mut next_id = 1usize;
        let panels = 10u32;
        for p in 0..panels {
            if next_id >= node_count {
                break;
            }
            nodes.push(sample_node(
                &format!("n-{next_id}"),
                "group",
                &format!("Panel {p}"),
                vec![0, p],
                Some(Bounds {
                    x: 10.0,
                    y: 10.0,
                    width: 500.0,
                    height: 300.0,
                }),
            ));
            next_id += 1;
            for g in 0..20u32 {
                if next_id >= node_count {
                    break;
                }
                nodes.push(sample_node(
                    &format!("n-{next_id}"),
                    "group",
                    &format!("Section {p}-{g}"),
                    vec![0, p, g],
                    Some(Bounds {
                        x: 20.0,
                        y: 20.0,
                        width: 200.0,
                        height: 100.0,
                    }),
                ));
                next_id += 1;
                for c in 0..9u32 {
                    if next_id >= node_count {
                        break;
                    }
                    let mut leaf = sample_node(
                        &format!("n-{next_id}"),
                        if c % 2 == 0 { "button" } else { "text_field" },
                        &format!("Control {p}-{g}-{c}"),
                        vec![0, p, g, c],
                        Some(Bounds {
                            x: 30.0,
                            y: 30.0,
                            width: 80.0,
                            height: 24.0,
                        }),
                    );
                    leaf.identifier = Some(format!("ctrl-{p}-{g}-{c}"));
                    if c == 8 && p == 9 && g == 19 {
                        leaf.name = "Export Report".into();
                        leaf.value = Some("ready".into());
                    }
                    nodes.push(leaf);
                    next_id += 1;
                }
            }
        }
        observation_with_nodes("obs-bench-2000", 42, nodes)
    }

    #[test]
    fn bench_flat_arena_2000_nodes() {
        use std::hint::black_box;
        use std::time::Instant;

        let obs = synthetic_observation(2000);
        assert_eq!(obs.nodes.len(), 2000);
        let picked_id = obs.nodes.last().unwrap().id.as_str();

        // Warmup & verify equivalence on 2,000 nodes.
        let mut arena = FlatTreeArena::from_observation(&obs);
        arena.update_picked_ancestors(Some(picked_id));
        let legacy_full = build_tree(&obs.nodes);
        assert_eq!(arena_to_tree_items(&arena, false), legacy_full);

        fn legacy_traverse(items: &[TreeItem], nodes: &[Node], picked_id: &str) -> usize {
            let mut visited = 0usize;
            for item in items {
                visited += 1;
                if !item.children.is_empty() {
                    let _ = black_box(tree_contains_node_id(item, nodes, picked_id));
                    visited += legacy_traverse(&item.children, nodes, picked_id);
                }
            }
            visited
        }

        fn arena_traverse(arena: &FlatTreeArena, idx: usize, search_active: bool) -> usize {
            let mut visited = 1usize;
            let children = arena.children(idx);
            let has_children = if search_active {
                children.iter().any(|&c| arena.is_visible(c))
            } else {
                !children.is_empty()
            };
            if has_children {
                let _ = black_box(arena.is_picked_ancestor(idx));
                for &c in children {
                    if !search_active || arena.is_visible(c) {
                        visited += arena_traverse(arena, c, search_active);
                    }
                }
            }
            visited
        }

        // 1. Static repaint benchmark (50 frames).
        let static_frames = 50;
        let t0 = Instant::now();
        let mut legacy_visited = 0usize;
        for _ in 0..static_frames {
            let cloned = obs.clone();
            let _ = black_box(has_overlay_geometry(&cloned));
            let picked_idx = cloned.nodes.iter().position(|n| n.id == picked_id).unwrap();
            let _ = black_box(parent_ancestor_name(&cloned.nodes, picked_idx));
            let full = build_tree(&cloned.nodes);
            let visible = filter_tree(&full, &cloned.nodes, "");
            legacy_visited += legacy_traverse(&visible, &cloned.nodes, picked_id);
        }
        let legacy_static = t0.elapsed();

        let t1 = Instant::now();
        let mut arena_visited = 0usize;
        for _ in 0..static_frames {
            debug_assert!(arena.matches_observation(&obs));
            let _ = black_box(arena.overlay_ready());
            let picked_idx = arena.node_index_by_id(picked_id).unwrap();
            let _ = black_box(arena.ancestor_name(&obs.nodes, picked_idx));
            let search_active = arena.update_search(&obs.nodes, "");
            arena.update_picked_ancestors(Some(picked_id));
            for &r in arena.roots() {
                if !search_active || arena.is_visible(r) {
                    arena_visited += arena_traverse(&arena, r, search_active);
                }
            }
        }
        let arena_static = t1.elapsed();
        assert_eq!(legacy_visited, arena_visited);

        // 2. Live filter keystroke benchmark (typing queries sequentially).
        let queries = [
            "e", "ex", "exp", "expo", "expor", "export", "panel 9", "ctrl-5", "button", "ready",
        ];
        let rounds = 5;
        let t2 = Instant::now();
        let mut legacy_filter_visited = 0usize;
        for _ in 0..rounds {
            for q in queries {
                let cloned = obs.clone();
                let full = build_tree(&cloned.nodes);
                let visible = filter_tree(&full, &cloned.nodes, q);
                legacy_filter_visited += legacy_traverse(&visible, &cloned.nodes, picked_id);
            }
        }
        let legacy_filter = t2.elapsed();

        let mut fresh_arena = FlatTreeArena::from_observation(&obs);
        fresh_arena.update_picked_ancestors(Some(picked_id));
        let t3 = Instant::now();
        let mut arena_filter_visited = 0usize;
        for _ in 0..rounds {
            for q in queries {
                let search_active = fresh_arena.update_search(&obs.nodes, q);
                for &r in fresh_arena.roots() {
                    if !search_active || fresh_arena.is_visible(r) {
                        arena_filter_visited += arena_traverse(&fresh_arena, r, search_active);
                    }
                }
            }
        }
        let arena_filter = t3.elapsed();
        assert_eq!(legacy_filter_visited, arena_filter_visited);

        eprintln!(
            "2000-node static repaint ({static_frames} frames): legacy={legacy_static:?}, arena={arena_static:?} ({:.1}x faster)",
            legacy_static.as_secs_f64() / arena_static.as_secs_f64().max(1e-9)
        );
        eprintln!(
            "2000-node live filter ({} keystrokes): legacy={legacy_filter:?}, arena={arena_filter:?} ({:.1}x faster)",
            queries.len() * rounds,
            legacy_filter.as_secs_f64() / arena_filter.as_secs_f64().max(1e-9)
        );
        assert!(arena_static < legacy_static);
        assert!(arena_filter < legacy_filter);
    }
}
