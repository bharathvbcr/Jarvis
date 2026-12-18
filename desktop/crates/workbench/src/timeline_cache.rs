//! Materialized timeline view models and bounded accessibility diff cache.
//!
//! Pre-materializes row labels, fallback facets, predecessor observation
//! lookups, offline trace search indexes, and bounded accessibility diffs so
//! steady-state UI repaints perform zero per-row string formatting or diff
//! recomputation.

use crate::changes::{self, Changes};
use crate::model::{Observation, Payload, Record, TimelineFacets, TraceJournal, TraceReplay};
use crate::present::{
    actor_label, humanize_token, phase_label, record_kind_label, record_stage_label,
};
use crate::timeline_stepper::{
    build_options, canonical_actor_value, canonical_stage_value, facets_from_event_kinds,
};
use serde_json::Value;
use std::collections::BTreeMap;
use std::collections::hash_map::DefaultHasher;
use std::hash::{Hash, Hasher};

/// Maximum number of accessibility diff entries retained in the LRU cache.
pub(crate) const MAX_DIFF_CACHE_ENTRIES: usize = 32;

/// Cheap fingerprint validating cached `LiveTimelineViewModel` state against
/// the current `records` slice and `records_offset`.
///
/// For small slices (<= 32 records, typical of unit tests that mutate
/// `app.records` directly), every record is hashed. For larger slices, a
/// deterministic set of 16 evenly spaced probes plus the slice pointer, length,
/// and offset are hashed in O(1) time.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct LiveRecordsFingerprint {
    len: usize,
    offset: usize,
    ptr: usize,
    sample_hash: u64,
}

impl LiveRecordsFingerprint {
    fn compute(records: &[Record], records_offset: usize) -> Self {
        let len = records.len();
        let mut hasher = DefaultHasher::new();
        len.hash(&mut hasher);
        records_offset.hash(&mut hasher);
        if len <= 32 {
            for (idx, rec) in records.iter().enumerate() {
                hash_record_probe(idx, rec, &mut hasher);
            }
        } else {
            // Probe first, second, last, second-to-last, and 12 evenly spaced interior indices.
            let mut prev = usize::MAX;
            for step in 0..16 {
                let idx = match step {
                    0 => 0,
                    1 => 1,
                    14 => len - 2,
                    15 => len - 1,
                    s => (s * (len - 1)) / 15,
                };
                if idx != prev {
                    hash_record_probe(idx, &records[idx], &mut hasher);
                    prev = idx;
                }
            }
        }
        Self {
            len,
            offset: records_offset,
            ptr: records.as_ptr() as usize,
            sample_hash: hasher.finish(),
        }
    }
}

fn hash_record_probe(idx: usize, record: &Record, hasher: &mut impl Hasher) {
    idx.hash(hasher);
    record.kind.hash(hasher);
    record.stage.hash(hasher);
    record.action_id.hash(hasher);
    record.actor.hash(hasher);
    record.epoch.hash(hasher);
    if let Some(obs) = &record.observation {
        true.hash(hasher);
        obs.observation_id.hash(hasher);
        obs.nodes.len().hash(hasher);
    } else {
        false.hash(hasher);
    }
}

fn format_live_row_label(index: usize, records_offset: usize, record: &Record) -> String {
    let stage = record_stage_label(&record.stage);
    let kind_and_stage = if stage.is_empty() {
        record_kind_label(&record.kind)
    } else {
        format!("{} · {stage}", record_kind_label(&record.kind))
    };
    let action_part = if record.action_id.is_empty() {
        "—"
    } else {
        record.action_id.as_str()
    };
    format!(
        "{} · {} · {} · {} · epoch {}",
        records_offset + index + 1,
        kind_and_stage,
        action_part,
        actor_label(&record.actor),
        record.epoch
    )
}

/// Pre-materialized view model for the live run timeline in `Workbench::run_ui`.
#[derive(Default)]
pub(crate) struct LiveTimelineViewModel {
    row_labels: Vec<String>,
    prev_observation_index: Vec<Option<usize>>,
    last_observation_index: Option<usize>,
    kind_counts: BTreeMap<String, usize>,
    stage_counts: BTreeMap<String, usize>,
    actor_counts: BTreeMap<String, usize>,
    fallback_facets: TimelineFacets,
    fallback_facets_dirty: bool,
    records_offset: usize,
    fingerprint: Option<LiveRecordsFingerprint>,

    // Telemetry counters for deterministic cache verification in tests.
    pub(crate) sync_hits: u64,
    pub(crate) full_rebuilds: u64,
    pub(crate) incremental_appends: u64,
    pub(crate) rows_formatted: u64,
    pub(crate) facet_rebuilds: u64,
}

impl LiveTimelineViewModel {
    /// Clears all cached timeline data while preserving telemetry counters.
    pub(crate) fn clear(&mut self) {
        self.row_labels.clear();
        self.prev_observation_index.clear();
        self.last_observation_index = None;
        self.kind_counts.clear();
        self.stage_counts.clear();
        self.actor_counts.clear();
        self.fallback_facets = TimelineFacets::default();
        self.fallback_facets_dirty = false;
        self.records_offset = 0;
        self.fingerprint = None;
    }

    /// Marks the cached state as stale so the next `sync` rebuilds from scratch.
    pub(crate) fn invalidate(&mut self) {
        self.fingerprint = None;
    }

    /// Ensures the view model matches `records` and `records_offset`.
    /// Returns immediately in O(1) when the fingerprint matches.
    pub(crate) fn sync(&mut self, records: &[Record], records_offset: usize) {
        let fp = LiveRecordsFingerprint::compute(records, records_offset);
        if self.fingerprint == Some(fp) {
            self.sync_hits += 1;
            return;
        }
        self.rebuild(records, records_offset, fp);
    }

    /// Incrementally appends newly received records from cursor polling,
    /// formatting only `records[prev_len..]`. Falls back to a full rebuild if
    /// `records_offset` changed or the cached length does not match `prev_len`.
    pub(crate) fn append_records(
        &mut self,
        records: &[Record],
        prev_len: usize,
        records_offset: usize,
    ) {
        if self.fingerprint.is_some()
            && self.records_offset == records_offset
            && self.row_labels.len() == prev_len
            && records.len() >= prev_len
        {
            let new_slice = &records[prev_len..];
            if !new_slice.is_empty() {
                self.row_labels.reserve(new_slice.len());
                self.prev_observation_index.reserve(new_slice.len());
                for (offset_idx, record) in new_slice.iter().enumerate() {
                    let index = prev_len + offset_idx;
                    self.push_record(index, records_offset, record);
                }
                self.fallback_facets_dirty = true;
                self.incremental_appends += 1;
            }
            self.fingerprint = Some(LiveRecordsFingerprint::compute(records, records_offset));
        } else {
            let fp = LiveRecordsFingerprint::compute(records, records_offset);
            self.rebuild(records, records_offset, fp);
        }
    }

    fn rebuild(&mut self, records: &[Record], records_offset: usize, fp: LiveRecordsFingerprint) {
        self.row_labels.clear();
        self.row_labels.reserve(records.len());
        self.prev_observation_index.clear();
        self.prev_observation_index.reserve(records.len());
        self.last_observation_index = None;
        self.kind_counts.clear();
        self.stage_counts.clear();
        self.actor_counts.clear();
        self.records_offset = records_offset;

        for (index, record) in records.iter().enumerate() {
            self.push_record(index, records_offset, record);
        }

        self.fallback_facets_dirty = true;
        self.fingerprint = Some(fp);
        self.full_rebuilds += 1;
    }

    fn push_record(&mut self, index: usize, records_offset: usize, record: &Record) {
        self.row_labels
            .push(format_live_row_label(index, records_offset, record));
        self.rows_formatted += 1;

        self.prev_observation_index
            .push(self.last_observation_index);
        if record.observation.is_some() {
            self.last_observation_index = Some(index);
        }

        if !record.kind.is_empty() {
            *self.kind_counts.entry(record.kind.clone()).or_default() += 1;
        }
        let stage = canonical_stage_value(&record.stage);
        if !stage.is_empty() {
            *self.stage_counts.entry(stage).or_default() += 1;
        }
        *self
            .actor_counts
            .entry(canonical_actor_value(&record.actor))
            .or_default() += 1;
    }

    /// Returns the pre-formatted row labels slice for `TimelineStepper::show`.
    pub(crate) fn row_labels(&self) -> &[String] {
        &self.row_labels
    }

    /// Returns the index of the nearest preceding record with an observation
    /// before `index` in O(1) time.
    pub(crate) fn preceding_observation_index(&self, index: usize) -> Option<usize> {
        self.prev_observation_index.get(index).copied().flatten()
    }

    /// Returns cached fallback facets, rebuilding them lazily from incremental
    /// counts only when records have changed.
    pub(crate) fn fallback_facets(&mut self) -> &TimelineFacets {
        if self.fallback_facets_dirty {
            self.fallback_facets = TimelineFacets {
                kinds: build_options(self.kind_counts.clone(), record_kind_label),
                stages: build_options(self.stage_counts.clone(), record_stage_label),
                actors: build_options(self.actor_counts.clone(), actor_label),
            };
            self.fallback_facets_dirty = false;
            self.facet_rebuilds += 1;
        }
        &self.fallback_facets
    }

    /// Estimates heap memory usage of the cached live timeline state in bytes.
    #[cfg(test)]
    pub(crate) fn estimated_bytes(&self) -> usize {
        let labels_bytes: usize = self
            .row_labels
            .iter()
            .map(|s| std::mem::size_of::<String>() + s.capacity())
            .sum();
        let prev_idx_bytes =
            self.prev_observation_index.capacity() * std::mem::size_of::<Option<usize>>();
        let counts_bytes: usize = self
            .kind_counts
            .keys()
            .chain(self.stage_counts.keys())
            .chain(self.actor_counts.keys())
            .map(|k| std::mem::size_of::<String>() + k.capacity() + std::mem::size_of::<usize>())
            .sum();
        labels_bytes + prev_idx_bytes + counts_bytes
    }
}

struct OfflineTraceEntry {
    kind_raw: String,
    kind_raw_lower: String,
    kind_label_lower: String,
    action_id_lower: String,
    reason_lower: String,
}

/// Pre-materialized view model for the offline trace timeline in `trace_summary_ui`.
#[derive(Default)]
pub(crate) struct OfflineTraceViewModel {
    cached_key: Option<(Option<u64>, Option<u64>)>,
    has_events: bool,
    facets: TimelineFacets,
    entries: Vec<OfflineTraceEntry>,
    all_row_labels: Vec<String>,
    cached_filter_kind: String,
    cached_filter_query: String,
    filter_synced: bool,
    is_unfiltered: bool,
    visible_indices: Vec<usize>,
    filtered_row_labels: Vec<String>,

    // Telemetry counters for deterministic cache verification in tests.
    pub(crate) payload_hits: u64,
    pub(crate) payload_rebuilds: u64,
    pub(crate) filter_hits: u64,
    pub(crate) filter_rebuilds: u64,
    pub(crate) facet_rebuilds: u64,
}

impl OfflineTraceViewModel {
    /// Clears cached payload and filter projections.
    pub(crate) fn clear(&mut self) {
        self.cached_key = None;
        self.has_events = false;
        self.facets = TimelineFacets::default();
        self.entries.clear();
        self.all_row_labels.clear();
        self.cached_filter_kind.clear();
        self.cached_filter_query.clear();
        self.filter_synced = false;
        self.is_unfiltered = true;
        self.visible_indices.clear();
        self.filtered_row_labels.clear();
    }

    /// Synchronizes indexed events, facets, and full row labels with the
    /// current `(journal, replay)` payload revisions.
    pub(crate) fn sync_payload(
        &mut self,
        journal: Option<&Payload<TraceJournal>>,
        replay: Option<&Payload<TraceReplay>>,
    ) {
        let key = (journal.map(|p| p.revision), replay.map(|p| p.revision));
        if self.cached_key == Some(key) {
            self.payload_hits += 1;
            return;
        }

        self.entries.clear();
        self.all_row_labels.clear();
        self.visible_indices.clear();
        self.filtered_row_labels.clear();
        self.filter_synced = false;

        let replay_data = replay.and_then(|p| p.parsed.as_ref());
        let replay_steps = replay_data
            .map(|r| r.steps.as_slice())
            .filter(|steps| !steps.is_empty());
        let journal_events = journal
            .and_then(|p| p.parsed.as_ref())
            .map(|j| j.events.as_slice())
            .filter(|events| !events.is_empty());

        let event_values: Vec<&Value> = if let Some(steps) = replay_steps {
            steps.iter().map(|s| &s.event).collect()
        } else if let Some(events) = journal_events {
            events.iter().collect()
        } else {
            Vec::new()
        };

        self.has_events = !event_values.is_empty();
        if self.has_events {
            self.facets = facets_from_event_kinds(
                event_values
                    .iter()
                    .filter_map(|ev| ev.get("kind").and_then(Value::as_str)),
            );
            self.facet_rebuilds += 1;

            self.entries.reserve(event_values.len());
            self.all_row_labels.reserve(event_values.len());

            for (idx, ev) in event_values.iter().enumerate() {
                let kind_raw = ev.get("kind").and_then(Value::as_str).unwrap_or("");
                let kind_label = if kind_raw.is_empty() {
                    "Event".to_owned()
                } else {
                    humanize_token(kind_raw)
                };
                let seq = ev.get("sequence").and_then(Value::as_u64).unwrap_or(0);
                let epoch = ev.get("epoch").and_then(Value::as_u64).unwrap_or(0);
                let action_id = ev.get("action_id").and_then(Value::as_str).unwrap_or("");
                let reason = ev.get("reason").and_then(Value::as_str).unwrap_or("");
                let phase_suffix = replay_data
                    .and_then(|r| Some((r.step_before(idx)?, r.steps.get(idx)?)))
                    .map(|(before, step)| {
                        format!(
                            " · {} → {}",
                            phase_label(&before.phase),
                            phase_label(&step.after.phase)
                        )
                    })
                    .unwrap_or_default();
                let action_part = if action_id.is_empty() {
                    "—"
                } else {
                    action_id
                };
                self.all_row_labels.push(format!(
                    "{} · {} · seq {} · {} · epoch {}{}",
                    idx + 1,
                    kind_label,
                    seq,
                    action_part,
                    epoch,
                    phase_suffix
                ));
                self.entries.push(OfflineTraceEntry {
                    kind_raw: kind_raw.to_owned(),
                    kind_raw_lower: kind_raw.to_lowercase(),
                    kind_label_lower: kind_label.to_lowercase(),
                    action_id_lower: action_id.to_lowercase(),
                    reason_lower: reason.to_lowercase(),
                });
            }
        } else {
            self.facets = TimelineFacets::default();
        }

        self.cached_key = Some(key);
        self.payload_rebuilds += 1;
    }

    /// Synchronizes filtered `visible_indices` and `row_labels` with the active
    /// `filter_kind` and `filter_query`. Performs zero allocations when filters
    /// have not changed.
    pub(crate) fn sync_filters(&mut self, filter_kind: &str, filter_query: &str) {
        if self.filter_synced
            && self.cached_filter_kind == filter_kind
            && self.cached_filter_query == filter_query
        {
            self.filter_hits += 1;
            return;
        }

        self.cached_filter_kind.clear();
        self.cached_filter_kind.push_str(filter_kind);
        self.cached_filter_query.clear();
        self.cached_filter_query.push_str(filter_query);

        let query_lower = filter_query.trim().to_lowercase();
        self.visible_indices.clear();
        self.filtered_row_labels.clear();

        if filter_kind.is_empty() && query_lower.is_empty() {
            self.is_unfiltered = true;
        } else {
            self.is_unfiltered = false;
            for (idx, entry) in self.entries.iter().enumerate() {
                if !filter_kind.is_empty() && entry.kind_raw != filter_kind {
                    continue;
                }
                if !query_lower.is_empty() {
                    let matches_query = entry.kind_raw_lower.contains(&query_lower)
                        || entry.kind_label_lower.contains(&query_lower)
                        || entry.action_id_lower.contains(&query_lower)
                        || entry.reason_lower.contains(&query_lower);
                    if !matches_query {
                        continue;
                    }
                }
                self.visible_indices.push(idx);
                self.filtered_row_labels
                    .push(self.all_row_labels[idx].clone());
            }
        }

        self.filter_synced = true;
        self.filter_rebuilds += 1;
    }

    pub(crate) fn has_events(&self) -> bool {
        self.has_events
    }

    pub(crate) fn facets(&self) -> &TimelineFacets {
        &self.facets
    }

    pub(crate) fn row_labels(&self) -> &[String] {
        if self.is_unfiltered {
            &self.all_row_labels
        } else {
            &self.filtered_row_labels
        }
    }

    pub(crate) fn original_index(&self, visible_pos: usize) -> Option<usize> {
        if self.is_unfiltered {
            (visible_pos < self.all_row_labels.len()).then_some(visible_pos)
        } else {
            self.visible_indices.get(visible_pos).copied()
        }
    }

    /// Estimates heap memory usage of the cached offline trace view model in bytes.
    #[cfg(test)]
    pub(crate) fn estimated_bytes(&self) -> usize {
        let all_labels_bytes: usize = self
            .all_row_labels
            .iter()
            .map(|s| std::mem::size_of::<String>() + s.capacity())
            .sum();
        let filtered_labels_bytes: usize = self
            .filtered_row_labels
            .iter()
            .map(|s| std::mem::size_of::<String>() + s.capacity())
            .sum();
        let entries_bytes: usize = self
            .entries
            .iter()
            .map(|e| {
                std::mem::size_of::<OfflineTraceEntry>()
                    + e.kind_raw.capacity()
                    + e.kind_raw_lower.capacity()
                    + e.kind_label_lower.capacity()
                    + e.action_id_lower.capacity()
                    + e.reason_lower.capacity()
            })
            .sum();
        let visible_bytes = self.visible_indices.capacity() * std::mem::size_of::<usize>();
        all_labels_bytes + filtered_labels_bytes + entries_bytes + visible_bytes
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct DiffCacheKey {
    before_observation_id: String,
    after_observation_id: String,
    before_node_count: usize,
    after_node_count: usize,
}

impl DiffCacheKey {
    fn from_observations(before: &Observation, after: &Observation) -> Self {
        Self {
            before_observation_id: before.observation_id.clone(),
            after_observation_id: after.observation_id.clone(),
            before_node_count: before.nodes.len(),
            after_node_count: after.nodes.len(),
        }
    }
}

struct DiffCacheEntry {
    key: DiffCacheKey,
    result: Result<Changes, String>,
}

/// Bounded LRU cache of `changes::accessibility` results keyed by observation
/// pair IDs and node counts.
pub(crate) struct AccessibilityDiffCache {
    capacity: usize,
    entries: Vec<DiffCacheEntry>,

    // Telemetry counters for deterministic cache verification in tests.
    pub(crate) hits: u64,
    pub(crate) misses: u64,
    pub(crate) evictions: u64,
}

impl Default for AccessibilityDiffCache {
    fn default() -> Self {
        Self::with_capacity(MAX_DIFF_CACHE_ENTRIES)
    }
}

impl AccessibilityDiffCache {
    pub(crate) fn with_capacity(capacity: usize) -> Self {
        let cap = capacity.max(1);
        Self {
            capacity: cap,
            entries: Vec::with_capacity(cap),
            hits: 0,
            misses: 0,
            evictions: 0,
        }
    }

    pub(crate) fn clear(&mut self) {
        self.entries.clear();
    }

    #[cfg(test)]
    pub(crate) fn len(&self) -> usize {
        self.entries.len()
    }

    /// Returns a cached accessibility diff for `(before, after)` or computes
    /// and caches it with LRU eviction when at capacity.
    pub(crate) fn get_or_compute(
        &mut self,
        before: &Observation,
        after: &Observation,
    ) -> &Result<Changes, String> {
        let key = DiffCacheKey::from_observations(before, after);
        if let Some(pos) = self.entries.iter().position(|e| e.key == key) {
            self.hits += 1;
            let entry = self.entries.remove(pos);
            self.entries.push(entry);
            let last = self.entries.len() - 1;
            return &self.entries[last].result;
        }

        self.misses += 1;
        let result = changes::accessibility(before, after);
        if self.entries.len() >= self.capacity {
            self.entries.remove(0);
            self.evictions += 1;
        }
        self.entries.push(DiffCacheEntry { key, result });
        let last = self.entries.len() - 1;
        &self.entries[last].result
    }

    /// Estimates heap memory usage of cached diffs in bytes.
    #[cfg(test)]
    pub(crate) fn estimated_bytes(&self) -> usize {
        self.entries
            .iter()
            .map(|e| {
                let key_bytes = std::mem::size_of::<DiffCacheKey>()
                    + e.key.before_observation_id.capacity()
                    + e.key.after_observation_id.capacity();
                let val_bytes = match &e.result {
                    Ok(c) => {
                        std::mem::size_of::<Changes>()
                            + c.rows
                                .iter()
                                .map(|r| std::mem::size_of::<String>() + r.capacity())
                                .sum::<usize>()
                    }
                    Err(msg) => std::mem::size_of::<String>() + msg.capacity(),
                };
                key_bytes + val_bytes
            })
            .sum()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::{Node, Screenshot, Window};
    use crate::timeline_stepper::fallback_facets_from_records;
    use serde_json::json;

    fn make_record(
        kind: &str,
        stage: &str,
        action_id: &str,
        actor: &str,
        epoch: u64,
        obs: Option<Observation>,
    ) -> Record {
        Record {
            kind: kind.into(),
            stage: stage.into(),
            action_id: action_id.into(),
            actor: actor.into(),
            epoch,
            observation: obs,
            receipt: None,
            event: None,
            reason: String::new(),
            before_observation_id: None,
            after_observation_id: None,
        }
    }

    fn make_obs(id: &str, node_count: usize, value_suffix: &str) -> Observation {
        let mut nodes = Vec::with_capacity(node_count);
        for i in 0..node_count {
            nodes.push(Node {
                id: format!("n-{i}"),
                role: if i == 0 {
                    "window".into()
                } else {
                    "text_field".into()
                },
                name: format!("Field {i}"),
                value: Some(format!("v-{i}-{value_suffix}")),
                enabled: true,
                editable: i % 2 == 0,
                actions: vec!["press".into()],
                native_path: vec![0, i as u32],
                identifier: Some(format!("id-{i}")),
                parent: if i == 0 { None } else { Some("n-0".into()) },
                bounds: None,
            });
        }
        Observation {
            observation_id: id.into(),
            epoch: 1,
            complete: true,
            truncated_reason: String::new(),
            window: Window {
                pid: 1,
                window_id: 2,
                title: "Bank".into(),
                foreground: true,
                bounds: None,
                scale: None,
            },
            nodes,
            screenshot: Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 100,
                height: 100,
            },
        }
    }

    #[test]
    fn live_view_model_append_formats_only_new_rows_and_matches_full_rebuild() {
        let mut vm = LiveTimelineViewModel::default();
        let mut records = vec![
            make_record(
                "observe",
                "before",
                "act-1",
                "agent",
                1,
                Some(make_obs("obs-1", 2, "a")),
            ),
            make_record("action", "dispatch", "act-1", "agent", 1, None),
        ];

        vm.sync(&records, 0);
        assert_eq!(vm.full_rebuilds, 1);
        assert_eq!(vm.rows_formatted, 2);
        assert_eq!(vm.preceding_observation_index(0), None);
        assert_eq!(vm.preceding_observation_index(1), Some(0));

        // Append 2 more records incrementally.
        let prev_len = records.len();
        records.push(make_record(
            "observe",
            "after",
            "act-1",
            "",
            2,
            Some(make_obs("obs-2", 2, "b")),
        ));
        records.push(make_record("verify", "", "act-2", "human", 2, None));
        vm.append_records(&records, prev_len, 0);

        assert_eq!(vm.full_rebuilds, 1);
        assert_eq!(vm.incremental_appends, 1);
        assert_eq!(vm.rows_formatted, 4);

        // Subsequent sync on unchanged records must be a cache hit.
        vm.sync(&records, 0);
        assert_eq!(vm.sync_hits, 1);
        assert_eq!(vm.full_rebuilds, 1);
        assert_eq!(vm.rows_formatted, 4);

        // Predecessor observation indices must be exact.
        assert_eq!(vm.preceding_observation_index(2), Some(0));
        assert_eq!(vm.preceding_observation_index(3), Some(2));

        // Fallback facets must match full rebuild from timeline_stepper.
        let facets = vm.fallback_facets().clone();
        assert_eq!(vm.facet_rebuilds, 1);
        let _ = vm.fallback_facets();
        assert_eq!(vm.facet_rebuilds, 1);
        let expected_facets = fallback_facets_from_records(&records);
        assert_eq!(facets, expected_facets);

        // Compare labels against a fresh full rebuild.
        let mut fresh = LiveTimelineViewModel::default();
        fresh.sync(&records, 0);
        assert_eq!(vm.row_labels(), fresh.row_labels());
    }

    #[test]
    fn live_view_model_rebuilds_on_direct_mutation_or_offset_change() {
        let mut vm = LiveTimelineViewModel::default();
        let mut records = vec![
            make_record("observe", "before", "act-1", "agent", 1, None),
            make_record("action", "action", "act-2", "agent", 1, None),
        ];

        vm.sync(&records, 0);
        assert_eq!(vm.full_rebuilds, 1);
        assert!(vm.row_labels()[0].starts_with("1 · "));

        // Changing offset must trigger rebuild.
        vm.sync(&records, 50);
        assert_eq!(vm.full_rebuilds, 2);
        assert!(vm.row_labels()[0].starts_with("51 · "));

        // Mutating a record in place (as unit tests do) must trigger rebuild.
        records[1].action_id = "act-mutated".into();
        vm.sync(&records, 50);
        assert_eq!(vm.full_rebuilds, 3);
        assert!(vm.row_labels()[1].contains("act-mutated"));
    }

    #[test]
    fn offline_view_model_caches_payload_and_filters() {
        let journal = Payload::<TraceJournal>::from_value(json!({
            "initial": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
            "state": {"run_id": "r", "session_id": "s", "epoch": 2, "sequence": 3, "phase": "completed", "step_index": 3},
            "events": [
                {"sequence": 1, "epoch": 1, "kind": "observe", "action_id": "act-1", "reason": ""},
                {"sequence": 2, "epoch": 1, "kind": "action_dispatch", "action_id": "act-2", "reason": "retry_timeout"},
                {"sequence": 3, "epoch": 2, "kind": "verify", "action_id": "act-3", "reason": ""}
            ]
        }));

        let mut vm = OfflineTraceViewModel::default();
        vm.sync_payload(Some(&journal), None);
        vm.sync_filters("", "");
        assert_eq!(vm.payload_rebuilds, 1);
        assert_eq!(vm.facet_rebuilds, 1);
        assert_eq!(vm.filter_rebuilds, 1);
        assert_eq!(vm.row_labels().len(), 3);
        assert_eq!(vm.original_index(2), Some(2));

        // Repeated sync with same payload and filters hits cache.
        vm.sync_payload(Some(&journal), None);
        vm.sync_filters("", "");
        assert_eq!(vm.payload_hits, 1);
        assert_eq!(vm.filter_hits, 1);
        assert_eq!(vm.payload_rebuilds, 1);
        assert_eq!(vm.filter_rebuilds, 1);

        // Applying a filter rebuilds only filtered projection, not payload/facets.
        vm.sync_payload(Some(&journal), None);
        vm.sync_filters("action_dispatch", "retry");
        assert_eq!(vm.payload_hits, 2);
        assert_eq!(vm.facet_rebuilds, 1);
        assert_eq!(vm.filter_rebuilds, 2);
        assert_eq!(vm.row_labels().len(), 1);
        assert_eq!(vm.original_index(0), Some(1));
        assert!(vm.row_labels()[0].contains("act-2"));

        // New payload revision triggers full payload rebuild.
        let journal2 = Payload::<TraceJournal>::from_value(json!({
            "initial": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
            "state": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 1, "phase": "completed", "step_index": 1},
            "events": [
                {"sequence": 1, "epoch": 1, "kind": "observe", "action_id": "act-new", "reason": ""}
            ]
        }));
        vm.sync_payload(Some(&journal2), None);
        vm.sync_filters("", "");
        assert_eq!(vm.payload_rebuilds, 2);
        assert_eq!(vm.facet_rebuilds, 2);
        assert_eq!(vm.row_labels().len(), 1);
        assert!(vm.row_labels()[0].contains("act-new"));
    }

    #[test]
    fn diff_cache_hits_on_revisit_and_enforces_lru_capacity() {
        let mut cache = AccessibilityDiffCache::with_capacity(MAX_DIFF_CACHE_ENTRIES);
        let obs_a = make_obs("obs-a", 10, "a");
        let obs_b = make_obs("obs-b", 10, "b");
        let obs_c = make_obs("obs-c", 10, "c");

        let res_ab_1 = cache.get_or_compute(&obs_a, &obs_b).as_ref().unwrap().total;
        let res_bc_1 = cache.get_or_compute(&obs_b, &obs_c).as_ref().unwrap().total;
        assert_eq!(cache.misses, 2);
        assert_eq!(cache.hits, 0);

        // Revisiting A->B and B->C hits cache without recomputing.
        let res_ab_2 = cache.get_or_compute(&obs_a, &obs_b).as_ref().unwrap().total;
        let res_bc_2 = cache.get_or_compute(&obs_b, &obs_c).as_ref().unwrap().total;
        assert_eq!(res_ab_1, res_ab_2);
        assert_eq!(res_bc_1, res_bc_2);
        assert_eq!(cache.misses, 2);
        assert_eq!(cache.hits, 2);

        // Changing node count invalidates key even for same observation IDs.
        let obs_b_bigger = make_obs("obs-b", 11, "b");
        let _ = cache.get_or_compute(&obs_a, &obs_b_bigger);
        assert_eq!(cache.misses, 3);

        // Fill beyond 32 entries and verify strict cap + LRU eviction.
        let mut bounded = AccessibilityDiffCache::default();
        for i in 0..40 {
            let before = make_obs(&format!("b-{i}"), 2, "0");
            let after = make_obs(&format!("a-{i}"), 2, "1");
            let _ = bounded.get_or_compute(&before, &after);
        }
        assert_eq!(bounded.len(), MAX_DIFF_CACHE_ENTRIES);
        assert_eq!(bounded.evictions, 8);
    }
}
