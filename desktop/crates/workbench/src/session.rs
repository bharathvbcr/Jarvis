//! Unified editor session state: capability draft, baseline tracking,
//! bounded undo/redo snapshot history, and raw JSON edit coalescing.
use crate::editor::{Document, PixelPoint, PixelRect, VisualAnchor};
use std::collections::VecDeque;
use std::time::{Duration, Instant};

pub const MAX_HISTORY_ENTRIES: usize = 64;
pub const MAX_HISTORY_BYTES: usize = 8 * 1024 * 1024;
pub const RAW_EDIT_COALESCE_WINDOW: Duration = Duration::from_millis(500);

#[derive(Clone)]
pub struct EditorSnapshot {
    pub source: String,
    pub editor: Option<Document>,
    pub editor_error: String,
    pub forms_stale: bool,
    bytes: usize,
}

impl EditorSnapshot {
    fn new(
        source: String,
        editor: Option<Document>,
        editor_error: String,
        forms_stale: bool,
    ) -> Self {
        let doc_bytes = if editor.is_some() { source.len() } else { 0 };
        let bytes = std::mem::size_of::<Self>()
            .saturating_add(source.len())
            .saturating_add(editor_error.len())
            .saturating_add(doc_bytes);
        Self {
            source,
            editor,
            editor_error,
            forms_stale,
            bytes,
        }
    }
}

struct RawEditBatch {
    before: EditorSnapshot,
    last_edit: Instant,
}

#[derive(Default)]
pub struct EditorSession {
    pub source: String,
    pub baseline: String,
    pub editor: Option<Document>,
    pub editor_error: String,
    pub forms_stale: bool,
    undo_stack: VecDeque<EditorSnapshot>,
    redo_stack: VecDeque<EditorSnapshot>,
    pending_raw_edit: Option<RawEditBatch>,
}

impl EditorSession {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn is_dirty(&self) -> bool {
        self.source != self.baseline
    }

    pub fn can_undo(&self) -> bool {
        !self.undo_stack.is_empty() || self.pending_raw_edit.is_some()
    }

    pub fn can_redo(&self) -> bool {
        !self.redo_stack.is_empty()
    }

    pub fn has_pending_raw_edit(&self) -> bool {
        self.pending_raw_edit.is_some()
    }

    #[cfg(test)]
    pub fn history_entries(&self) -> usize {
        self.undo_stack.len() + self.redo_stack.len() + usize::from(self.pending_raw_edit.is_some())
    }

    pub fn history_bytes(&self) -> usize {
        let undo_bytes: usize = self.undo_stack.iter().map(|s| s.bytes).sum();
        let redo_bytes: usize = self.redo_stack.iter().map(|s| s.bytes).sum();
        let pending_bytes = self
            .pending_raw_edit
            .as_ref()
            .map_or(0, |batch| batch.before.bytes);
        undo_bytes
            .saturating_add(redo_bytes)
            .saturating_add(pending_bytes)
    }

    fn current_snapshot(&self) -> EditorSnapshot {
        EditorSnapshot::new(
            self.source.clone(),
            self.editor.clone(),
            self.editor_error.clone(),
            self.forms_stale,
        )
    }

    fn restore_snapshot(&mut self, snapshot: EditorSnapshot) {
        self.source = snapshot.source;
        self.editor = snapshot.editor;
        self.editor_error = snapshot.editor_error;
        self.forms_stale = snapshot.forms_stale;
    }

    fn push_undo_snapshot(&mut self, snapshot: EditorSnapshot) {
        if snapshot.bytes > MAX_HISTORY_BYTES {
            return;
        }
        while self.undo_stack.len() + self.redo_stack.len() >= MAX_HISTORY_ENTRIES
            || self.history_bytes().saturating_add(snapshot.bytes) > MAX_HISTORY_BYTES
        {
            if self.undo_stack.pop_front().is_none() && self.redo_stack.pop_front().is_none() {
                break;
            }
        }
        if self.undo_stack.len() + self.redo_stack.len() < MAX_HISTORY_ENTRIES
            && self.history_bytes().saturating_add(snapshot.bytes) <= MAX_HISTORY_BYTES
        {
            self.undo_stack.push_back(snapshot);
        }
    }

    fn push_redo_snapshot(&mut self, snapshot: EditorSnapshot) {
        if snapshot.bytes > MAX_HISTORY_BYTES {
            return;
        }
        while self.undo_stack.len() + self.redo_stack.len() >= MAX_HISTORY_ENTRIES
            || self.history_bytes().saturating_add(snapshot.bytes) > MAX_HISTORY_BYTES
        {
            if self.redo_stack.pop_front().is_none() && self.undo_stack.pop_front().is_none() {
                break;
            }
        }
        if self.undo_stack.len() + self.redo_stack.len() < MAX_HISTORY_ENTRIES
            && self.history_bytes().saturating_add(snapshot.bytes) <= MAX_HISTORY_BYTES
        {
            self.redo_stack.push_back(snapshot);
        }
    }

    /// Commit any in-progress raw JSON coalescing batch onto the undo stack.
    pub fn flush_raw_edit(&mut self) {
        if let Some(batch) = self.pending_raw_edit.take()
            && batch.before.source != self.source
        {
            self.redo_stack.clear();
            self.push_undo_snapshot(batch.before);
        }
    }

    /// Commit an in-progress raw JSON edit batch once the idle window elapses.
    pub fn flush_raw_edit_if_idle(&mut self, now: Instant) {
        if let Some(batch) = &self.pending_raw_edit
            && now.duration_since(batch.last_edit) >= RAW_EDIT_COALESCE_WINDOW
        {
            self.flush_raw_edit();
        }
    }

    /// Load a newly read immutable capability baseline and reset history.
    pub fn load_baseline(&mut self, source: String) {
        self.source = source.clone();
        self.baseline = source;
        self.undo_stack.clear();
        self.redo_stack.clear();
        self.pending_raw_edit = None;
        self.forms_stale = false;
        self.sync_compiled_document();
    }

    /// Sync structured forms from a backend-compiled source without clearing
    /// baseline or undo/redo history.
    pub fn sync_compiled_document(&mut self) {
        self.forms_stale = false;
        match Document::from_compiled_source(&self.source) {
            Ok(document) => {
                self.editor = Some(document);
                self.editor_error.clear();
            }
            Err(error) => {
                self.editor = None;
                self.editor_error =
                    format!("Structured editor cannot preserve this document: {error}");
            }
        }
    }

    /// Record a discrete undo snapshot after `Document::ui` mutated `self.editor`
    /// and produced `next_source`.
    pub fn record_form_edit(
        &mut self,
        prev_source: String,
        prev_error: String,
        prev_stale: bool,
        next_source: String,
    ) {
        if prev_source == next_source {
            return;
        }
        self.flush_raw_edit();
        let prev_editor = Document::try_parse_draft(&prev_source).ok();
        let before = EditorSnapshot::new(prev_source, prev_editor, prev_error, prev_stale);
        self.redo_stack.clear();
        self.push_undo_snapshot(before);
        self.source = next_source;
        self.editor_error.clear();
        self.forms_stale = false;
    }

    /// Handle a raw JSON `TextEdit` mutation. Consecutive edits within
    /// `RAW_EDIT_COALESCE_WINDOW` (500 ms) coalesce into one undo snapshot.
    /// Losslessly parses the draft to keep structured forms synced without
    /// certifying compilation; if temporarily invalid, preserves the last valid
    /// `Document` and marks `forms_stale = true`.
    pub fn apply_raw_json_edit_at(&mut self, prev_source: Option<String>, now: Instant) {
        let start_new_batch = match &mut self.pending_raw_edit {
            Some(batch) if now.duration_since(batch.last_edit) < RAW_EDIT_COALESCE_WINDOW => {
                batch.last_edit = now;
                false
            }
            Some(_) => {
                self.flush_raw_edit();
                true
            }
            None => true,
        };
        if start_new_batch && let Some(prev_source) = prev_source {
            let before = EditorSnapshot::new(
                prev_source,
                self.editor.clone(),
                self.editor_error.clone(),
                self.forms_stale,
            );
            self.redo_stack.clear();
            self.pending_raw_edit = Some(RawEditBatch {
                before,
                last_edit: now,
            });
        }
        match Document::try_parse_draft(&self.source) {
            Ok(document) => {
                self.editor = Some(document);
                self.editor_error.clear();
                self.forms_stale = false;
            }
            Err(error) => {
                if self.editor.is_some() {
                    self.forms_stale = true;
                    self.editor_error = format!(
                        "Raw JSON has a syntax or schema error; structured forms are paused at the last valid state until fixed: {error}"
                    );
                } else {
                    self.forms_stale = false;
                    self.editor_error =
                        format!("Structured editor cannot preserve this document: {error}");
                }
            }
        }
    }

    /// Insert a visual anchor from a run as a single undoable step.
    pub fn insert_visual_anchor(&mut self, key: &str, visual: VisualAnchor) -> Result<(), String> {
        self.edit_document(
            "Fix invalid raw JSON before inserting a visual anchor.",
            "Compile a capability before inserting an anchor",
            |document| document.insert_visual(key, visual),
        )
    }

    /// Update a saved visual target's search region and click point as a single undoable step.
    pub fn update_visual_anchor(
        &mut self,
        key: &str,
        search: PixelRect,
        click: PixelPoint,
    ) -> Result<(), String> {
        self.edit_document(
            "Fix invalid raw JSON before editing a visual anchor.",
            "Compile a capability before editing an anchor",
            |document| document.update_visual_anchor(key, search, click),
        )
    }

    /// Insert a semantic target picked from a captured frame as a single undoable step.
    pub fn insert_semantic_target(
        &mut self,
        key: &str,
        role: &str,
        name: &str,
        identifier: &str,
        ancestor: &str,
    ) -> Result<(), String> {
        self.edit_document(
            "Fix invalid raw JSON before picking a semantic target.",
            "Compile or load a capability before picking a semantic target.",
            |document| document.insert_semantic_target(key, role, name, identifier, ancestor),
        )
    }

    /// Apply a structured mutation to the parsed document as one undoable step.
    fn edit_document(
        &mut self,
        stale_error: &str,
        missing_error: &str,
        mutate: impl FnOnce(&mut Document) -> Result<(), String>,
    ) -> Result<(), String> {
        if self.forms_stale {
            return Err(stale_error.into());
        }
        let document = self.editor.as_ref().ok_or(missing_error)?;
        let mut next = document.clone();
        mutate(&mut next)?;
        let source = next.source()?;
        self.flush_raw_edit();
        let before = self.current_snapshot();
        self.redo_stack.clear();
        self.push_undo_snapshot(before);
        self.editor = Some(next);
        self.source = source;
        self.editor_error.clear();
        self.forms_stale = false;
        Ok(())
    }

    /// Restore `baseline` as a single undoable step.
    pub fn revert_to_baseline(&mut self) -> bool {
        if !self.is_dirty() {
            return false;
        }
        self.flush_raw_edit();
        let before = self.current_snapshot();
        self.redo_stack.clear();
        self.push_undo_snapshot(before);
        self.source = self.baseline.clone();
        self.forms_stale = false;
        if self.baseline.is_empty() {
            self.editor = None;
            self.editor_error.clear();
        } else {
            self.sync_compiled_document();
        }
        true
    }

    /// Step backward one snapshot.
    pub fn undo(&mut self) -> bool {
        self.flush_raw_edit();
        let Some(previous) = self.undo_stack.pop_back() else {
            return false;
        };
        let current = self.current_snapshot();
        self.push_redo_snapshot(current);
        self.restore_snapshot(previous);
        true
    }

    /// Step forward one snapshot.
    pub fn redo(&mut self) -> bool {
        self.flush_raw_edit();
        let Some(next) = self.redo_stack.pop_back() else {
            return false;
        };
        let current = self.current_snapshot();
        self.push_undo_snapshot(current);
        self.restore_snapshot(next);
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::editor::{PixelPoint, PixelRect};

    fn sample_source() -> String {
        include_str!("../../../../examples/balance.json").to_string()
    }

    fn sample_anchor() -> VisualAnchor {
        VisualAnchor {
            png_base64: "test-png".into(),
            sha256: "a".repeat(64),
            width: 16,
            height: 16,
            frame_width: 64,
            frame_height: 64,
            window_width: 64.0,
            window_height: 64.0,
            scale: 1.0,
            search: PixelRect {
                x: 0,
                y: 0,
                width: 32,
                height: 32,
            },
            click: PixelPoint { x: 8, y: 8 },
        }
    }

    #[test]
    fn raw_edits_coalesce_within_500ms_and_split_after_idle() {
        let mut session = EditorSession::new();
        let base = sample_source();
        session.load_baseline(base.clone());
        let t0 = Instant::now();

        let prev = session.source.clone();
        session.source = base.replace("\"1\"", "\"1a\"");
        session.apply_raw_json_edit_at(Some(prev), t0);

        session.source = base.replace("\"1\"", "\"1ab\"");
        session.apply_raw_json_edit_at(None, t0 + Duration::from_millis(200));

        session.source = base.replace("\"1\"", "\"1abc\"");
        session.apply_raw_json_edit_at(None, t0 + Duration::from_millis(450));

        // Still one coalesced step.
        assert_eq!(session.history_entries(), 1);
        assert!(session.is_dirty());
        assert!(session.editor.is_some());
        assert!(!session.forms_stale);

        // After 500 ms idle, a new edit creates a second undo step.
        let prev2 = session.source.clone();
        session.source = base.replace("\"1\"", "\"2\"");
        session.apply_raw_json_edit_at(Some(prev2), t0 + Duration::from_millis(1000));
        session.flush_raw_edit_if_idle(t0 + Duration::from_millis(1600));
        assert_eq!(session.history_entries(), 2);

        // Undo steps back to "1abc", then to baseline "1".
        assert!(session.undo());
        assert!(session.source.contains("\"1abc\""));
        assert!(session.undo());
        assert_eq!(session.source, base);
        assert!(!session.is_dirty());
        assert!(!session.can_undo());

        // Redo restores both steps.
        assert!(session.redo());
        assert!(session.source.contains("\"1abc\""));
        assert!(session.redo());
        assert!(session.source.contains("\"2\""));
        assert!(!session.can_redo());
    }

    #[test]
    fn revert_to_baseline_is_a_single_undoable_step() {
        let mut session = EditorSession::new();
        let base = sample_source();
        session.load_baseline(base.clone());
        let edited = base.replace("\"1\"", "\"9\"");
        session.record_form_edit(base.clone(), String::new(), false, edited.clone());
        assert!(session.is_dirty());

        assert!(session.revert_to_baseline());
        assert!(!session.is_dirty());
        assert_eq!(session.source, base);
        assert!(session.can_undo());

        assert!(session.undo());
        assert!(session.is_dirty());
        assert_eq!(session.source, edited);
    }

    #[test]
    fn invalid_raw_json_preserves_last_valid_document_and_resyncs() {
        let mut session = EditorSession::new();
        let base = sample_source();
        session.load_baseline(base.clone());
        let t0 = Instant::now();

        let prev = session.source.clone();
        session.source.push_str("{broken");
        session.apply_raw_json_edit_at(Some(prev), t0);
        assert!(session.editor.is_some());
        assert!(session.forms_stale);
        assert!(!session.editor_error.is_empty());

        // Fixing the JSON resyncs automatically.
        session.source = base.replace("\"1\"", "\"3\"");
        session.apply_raw_json_edit_at(None, t0 + Duration::from_millis(100));
        assert!(session.editor.is_some());
        assert!(!session.forms_stale);
        assert!(session.editor_error.is_empty());
        assert!(
            session
                .editor
                .as_ref()
                .unwrap()
                .source()
                .unwrap()
                .contains("\"3\"")
        );
    }

    #[test]
    fn visual_anchor_insertion_is_undoable_and_redoable() {
        let mut session = EditorSession::new();
        let base = sample_source();
        session.load_baseline(base.clone());

        session
            .insert_visual_anchor("my_visual", sample_anchor())
            .unwrap();
        assert!(session.is_dirty());
        assert!(session.source.contains("my_visual"));

        assert!(session.undo());
        assert!(!session.is_dirty());
        assert_eq!(session.source, base);
        assert!(!session.source.contains("my_visual"));

        assert!(session.redo());
        assert!(session.is_dirty());
        assert!(session.source.contains("my_visual"));
    }

    #[test]
    fn semantic_target_insertion_is_undoable_and_redoable() {
        let mut session = EditorSession::new();
        let base = sample_source();
        session.load_baseline(base.clone());

        session
            .insert_semantic_target("submit_btn", "button", "Submit", "btn-submit", "Form")
            .unwrap();
        assert!(session.is_dirty());
        assert!(session.source.contains("submit_btn"));

        assert!(session.undo());
        assert_eq!(session.source, base);
        assert!(!session.is_dirty());

        assert!(session.redo());
        assert!(session.source.contains("submit_btn"));
    }

    #[test]
    fn history_respects_64_entry_cap_and_8_mib_memory_bound() {
        // Test 64-entry cap with small edits.
        let mut session = EditorSession::new();
        session.load_baseline("v0".into());
        for i in 1..=80 {
            let prev = session.source.clone();
            session.record_form_edit(prev, String::new(), false, format!("v{i}"));
        }
        assert!(session.history_entries() <= MAX_HISTORY_ENTRIES);
        assert_eq!(session.history_entries(), MAX_HISTORY_ENTRIES);

        // Test 8 MiB memory cap with ~1 MiB sources.
        let mut large = EditorSession::new();
        let one_mib = "x".repeat(1024 * 1024);
        large.load_baseline(one_mib.clone());
        for i in 0..16 {
            let prev = large.source.clone();
            let mut next = one_mib.clone();
            next.replace_range(0..4, &format!("{i:04}"));
            large.record_form_edit(prev, String::new(), false, next);
            assert!(
                large.history_bytes() <= MAX_HISTORY_BYTES,
                "history bytes {} exceeded 8 MiB on iteration {i}",
                large.history_bytes()
            );
        }
        assert!(large.history_entries() <= 8);
        assert!(large.history_bytes() <= MAX_HISTORY_BYTES);
    }
}
