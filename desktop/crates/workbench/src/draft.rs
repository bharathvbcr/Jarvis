use crate::editor::Document;
use crate::model::{Capability, Input};
use std::collections::VecDeque;
use std::path::Path;

pub const MAX_TABS: usize = 16;
pub const MAX_UNDO_HISTORY: usize = 100;

#[derive(Clone)]
pub enum EditCommand {
    StructuredEdit {
        before_doc: Box<Document>,
        after_doc: Box<Document>,
        before_source: String,
        after_source: String,
    },
    InsertVisualAnchor {
        key: String,
        before_doc: Box<Document>,
        after_doc: Box<Document>,
        before_source: String,
        after_source: String,
    },
    RawJsonPatch {
        before_source: String,
        after_source: String,
        before_doc: Option<Box<Document>>,
        after_doc: Option<Box<Document>>,
        before_stale: bool,
        after_stale: bool,
    },
    RevertToBaseline {
        before_source: String,
        after_source: String,
        before_doc: Option<Box<Document>>,
        after_doc: Option<Box<Document>>,
        before_stale: bool,
        after_stale: bool,
    },
}

impl EditCommand {
    pub fn label(&self) -> String {
        match self {
            Self::StructuredEdit { .. } => "structured edit".into(),
            Self::InsertVisualAnchor { key, .. } => format!("visual anchor '{key}' insertion"),
            Self::RawJsonPatch { .. } => "raw JSON edit".into(),
            Self::RevertToBaseline { .. } => "revert to baseline".into(),
        }
    }
}

#[derive(Default)]
pub struct EditHistory {
    undo_stack: VecDeque<EditCommand>,
    redo_stack: Vec<EditCommand>,
}

impl EditHistory {
    pub fn push(&mut self, command: EditCommand) {
        self.redo_stack.clear();
        self.undo_stack.push_back(command);
        while self.undo_stack.len() > MAX_UNDO_HISTORY {
            self.undo_stack.pop_front();
        }
    }

    pub fn clear(&mut self) {
        self.undo_stack.clear();
        self.redo_stack.clear();
    }

    pub fn can_undo(&self) -> bool {
        !self.undo_stack.is_empty()
    }

    pub fn can_redo(&self) -> bool {
        !self.redo_stack.is_empty()
    }

    #[cfg(test)]
    pub fn undo_len(&self) -> usize {
        self.undo_stack.len()
    }

    #[cfg(test)]
    pub fn redo_len(&self) -> usize {
        self.redo_stack.len()
    }
}

pub struct DraftTab {
    pub id: u64,
    pub capability_path: String,
    pub compiled_path: String,
    pub source: String,
    pub baseline: String,
    pub editor: Option<Document>,
    pub editor_stale: bool,
    pub editor_error: String,
    pub compiled_source: String,
    pub compiler_error: String,
    pub digest: String,
    pub capability: Option<Capability>,
    pub inputs: Vec<Input>,
    pub contract_path: String,
    pub history: EditHistory,
}

impl DraftTab {
    pub fn new(id: u64) -> Self {
        Self {
            id,
            capability_path: String::new(),
            compiled_path: String::new(),
            source: String::new(),
            baseline: String::new(),
            editor: None,
            editor_stale: false,
            editor_error: String::new(),
            compiled_source: String::new(),
            compiler_error: String::new(),
            digest: String::new(),
            capability: None,
            inputs: Vec::new(),
            contract_path: String::new(),
            history: EditHistory::default(),
        }
    }

    pub fn is_dirty(&self) -> bool {
        self.source != self.baseline
    }

    pub fn is_pristine_empty(&self) -> bool {
        self.capability_path.is_empty()
            && self.source.is_empty()
            && self.baseline.is_empty()
            && self.capability.is_none()
            && self.editor.is_none()
    }

    pub fn title(&self) -> String {
        if let Some(capability) = &self.capability
            && !capability.id.is_empty()
        {
            return capability.id.clone();
        }
        if let Some(document) = &self.editor
            && !document.id().is_empty()
        {
            return document.id().to_owned();
        }
        if !self.capability_path.is_empty() {
            return Path::new(&self.capability_path)
                .file_name()
                .and_then(|name| name.to_str())
                .filter(|name| !name.is_empty())
                .unwrap_or(&self.capability_path)
                .to_owned();
        }
        "Untitled".into()
    }

    pub fn current_compilation(&self) -> bool {
        self.capability.is_some()
            && self.editor_error.is_empty()
            && !self.editor_stale
            && !self.digest.is_empty()
            && self.source == self.compiled_source
            && self.capability_path == self.compiled_path
    }

    pub fn apply_structured_edit(
        &mut self,
        before_doc: Document,
        before_source: String,
        after_doc: Document,
        after_source: String,
    ) {
        self.editor = Some(after_doc.clone());
        self.editor_stale = false;
        self.editor_error.clear();
        self.source = after_source.clone();
        self.compiler_error.clear();
        self.history.push(EditCommand::StructuredEdit {
            before_doc: Box::new(before_doc),
            after_doc: Box::new(after_doc),
            before_source,
            after_source,
        });
    }

    pub fn apply_visual_anchor(
        &mut self,
        key: String,
        before_doc: Document,
        before_source: String,
        after_doc: Document,
        after_source: String,
    ) {
        self.editor = Some(after_doc.clone());
        self.editor_stale = false;
        self.editor_error.clear();
        self.source = after_source.clone();
        self.compiler_error.clear();
        self.history.push(EditCommand::InsertVisualAnchor {
            key,
            before_doc: Box::new(before_doc),
            after_doc: Box::new(after_doc),
            before_source,
            after_source,
        });
    }

    pub fn apply_raw_json_edit(&mut self, before_source: String, after_source: String) {
        let before_doc = self.editor.clone().map(Box::new);
        let before_stale = self.editor_stale;
        self.source = after_source.clone();
        self.compiler_error.clear();
        match Document::from_compiled_source(&after_source) {
            Ok(document) => {
                self.editor = Some(document);
                self.editor_stale = false;
                self.editor_error.clear();
            }
            Err(error) => {
                if self.editor.is_some() {
                    self.editor_stale = true;
                }
                self.editor_error = format!(
                    "Raw JSON has syntax or schema errors; structured forms are read-only until JSON parses cleanly: {error}"
                );
            }
        }
        let after_doc = self.editor.clone().map(Box::new);
        let after_stale = self.editor_stale;
        self.history.push(EditCommand::RawJsonPatch {
            before_source,
            after_source,
            before_doc,
            after_doc,
            before_stale,
            after_stale,
        });
    }

    pub fn revert_to_baseline(&mut self) -> bool {
        if !self.is_dirty() {
            return false;
        }
        let before_source = self.source.clone();
        let before_doc = self.editor.clone().map(Box::new);
        let before_stale = self.editor_stale;
        let after_source = self.baseline.clone();
        let (after_doc, after_stale, editor_error) = if after_source.is_empty() {
            (None, false, String::new())
        } else {
            match Document::from_compiled_source(&after_source) {
                Ok(document) => (Some(Box::new(document)), false, String::new()),
                Err(error) => (
                    self.editor.clone().map(Box::new),
                    self.editor.is_some(),
                    format!("Structured editor cannot preserve baseline document: {error}"),
                ),
            }
        };
        self.source = after_source.clone();
        self.editor = after_doc.as_deref().cloned();
        self.editor_stale = after_stale;
        self.editor_error = editor_error;
        self.compiler_error.clear();
        self.history.push(EditCommand::RevertToBaseline {
            before_source,
            after_source,
            before_doc,
            after_doc,
            before_stale,
            after_stale,
        });
        true
    }

    pub fn undo(&mut self) -> Option<String> {
        let command = self.history.undo_stack.pop_back()?;
        let label = command.label();
        match &command {
            EditCommand::StructuredEdit {
                before_doc,
                before_source,
                ..
            }
            | EditCommand::InsertVisualAnchor {
                before_doc,
                before_source,
                ..
            } => {
                self.editor = Some((**before_doc).clone());
                self.editor_stale = false;
                self.editor_error.clear();
                self.source = before_source.clone();
            }
            EditCommand::RawJsonPatch {
                before_source,
                before_doc,
                before_stale,
                ..
            }
            | EditCommand::RevertToBaseline {
                before_source,
                before_doc,
                before_stale,
                ..
            } => {
                self.source = before_source.clone();
                self.editor = before_doc.as_deref().cloned();
                self.editor_stale = *before_stale;
                self.refresh_stale_error();
            }
        }
        self.compiler_error.clear();
        self.history.redo_stack.push(command);
        Some(label)
    }

    pub fn redo(&mut self) -> Option<String> {
        let command = self.history.redo_stack.pop()?;
        let label = command.label();
        match &command {
            EditCommand::StructuredEdit {
                after_doc,
                after_source,
                ..
            }
            | EditCommand::InsertVisualAnchor {
                after_doc,
                after_source,
                ..
            } => {
                self.editor = Some((**after_doc).clone());
                self.editor_stale = false;
                self.editor_error.clear();
                self.source = after_source.clone();
            }
            EditCommand::RawJsonPatch {
                after_source,
                after_doc,
                after_stale,
                ..
            }
            | EditCommand::RevertToBaseline {
                after_source,
                after_doc,
                after_stale,
                ..
            } => {
                self.source = after_source.clone();
                self.editor = after_doc.as_deref().cloned();
                self.editor_stale = *after_stale;
                self.refresh_stale_error();
            }
        }
        self.compiler_error.clear();
        self.history.undo_stack.push_back(command);
        while self.history.undo_stack.len() > MAX_UNDO_HISTORY {
            self.history.undo_stack.pop_front();
        }
        Some(label)
    }

    fn refresh_stale_error(&mut self) {
        if self.editor_stale {
            match Document::from_compiled_source(&self.source) {
                Ok(document) => {
                    self.editor = Some(document);
                    self.editor_stale = false;
                    self.editor_error.clear();
                }
                Err(error) => {
                    self.editor_error = format!(
                        "Raw JSON has syntax or schema errors; structured forms are read-only until JSON parses cleanly: {error}"
                    );
                }
            }
        } else {
            self.editor_error.clear();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::{DraftTab, MAX_UNDO_HISTORY};

    #[test]
    fn undo_history_is_capped_at_max_commands() {
        let mut tab = DraftTab::new(1);
        tab.baseline = "{}".into();
        tab.source = "{}".into();
        for i in 0..(MAX_UNDO_HISTORY + 25) {
            let before = tab.source.clone();
            let after = format!("{{\"step\":{i}}}");
            tab.apply_raw_json_edit(before, after);
        }
        assert_eq!(tab.history.undo_len(), MAX_UNDO_HISTORY);
        for _ in 0..MAX_UNDO_HISTORY {
            assert!(tab.undo().is_some());
        }
        assert!(tab.undo().is_none());
        assert_eq!(tab.history.redo_len(), MAX_UNDO_HISTORY);
    }
}
