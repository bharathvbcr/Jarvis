//! Local draft autosave and startup recovery.
//! Sensitive runtime credentials and `Parameter.sensitive` invocation values
//! are never serialized or written to disk.
use crate::draft::{DraftTab, MAX_TABS};
use crate::editor::Document;
use crate::model::{Input, Parameter};
use serde::{Deserialize, Serialize};
use std::fs;
use std::path::{Path, PathBuf};

const RECOVERY_DIR: &str = ".local/workbench-drafts";
const RECOVERY_FILE: &str = "drafts.json";
const MAX_RECOVERY_BYTES: u64 = 20 * 1024 * 1024;

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SavedInput {
    pub name: String,
    pub kind: String,
    pub text: String,
    pub currency: String,
    pub boolean: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SavedDraft {
    pub capability_path: String,
    pub source: String,
    pub baseline: String,
    pub contract_path: String,
    #[serde(default)]
    pub non_sensitive_inputs: Vec<SavedInput>,
}

#[derive(Serialize, Deserialize)]
struct RecoveryBundle {
    version: u32,
    drafts: Vec<SavedDraft>,
}

pub fn recovery_file(root: &Path) -> PathBuf {
    root.join(RECOVERY_DIR).join(RECOVERY_FILE)
}

pub fn load_drafts(root: &Path) -> Vec<SavedDraft> {
    let path = recovery_file(root);
    let Ok(metadata) = fs::metadata(&path) else {
        return Vec::new();
    };
    if !metadata.is_file() || metadata.len() > MAX_RECOVERY_BYTES {
        return Vec::new();
    }
    let Ok(bytes) = fs::read(&path) else {
        return Vec::new();
    };
    let Ok(bundle) = serde_json::from_slice::<RecoveryBundle>(&bytes) else {
        return Vec::new();
    };
    if bundle.version != 1 {
        return Vec::new();
    }
    bundle
        .drafts
        .into_iter()
        .filter(|draft| draft.source != draft.baseline && draft.source.len() <= 1024 * 1024)
        .take(MAX_TABS)
        .collect()
}

pub fn save_drafts(root: &Path, tabs: &[DraftTab]) -> Result<(), String> {
    if !root.is_dir() {
        return Ok(());
    }
    let drafts: Vec<SavedDraft> = tabs
        .iter()
        .filter(|tab| tab.is_dirty() && tab.source.len() <= 1024 * 1024)
        .take(MAX_TABS)
        .map(|tab| SavedDraft {
            capability_path: tab.capability_path.clone(),
            source: tab.source.clone(),
            baseline: tab.baseline.clone(),
            contract_path: tab.contract_path.clone(),
            non_sensitive_inputs: tab
                .inputs
                .iter()
                .filter(|input| !input.parameter.sensitive)
                .map(|input| SavedInput {
                    name: input.parameter.name.clone(),
                    kind: input.parameter.kind.clone(),
                    text: input.text.clone(),
                    currency: input.currency.clone(),
                    boolean: input.boolean,
                })
                .collect(),
        })
        .collect();
    if drafts.is_empty() {
        clear_drafts(root);
        return Ok(());
    }
    let path = recovery_file(root);
    let Some(parent) = path.parent() else {
        return Err("Invalid recovery directory path.".into());
    };
    fs::create_dir_all(parent).map_err(|e| format!("Cannot create recovery directory: {e}"))?;
    let payload = serde_json::to_vec_pretty(&RecoveryBundle { version: 1, drafts })
        .map_err(|e| format!("Cannot serialize recovery drafts: {e}"))?;
    let tmp = parent.join(format!("{RECOVERY_FILE}.tmp"));
    fs::write(&tmp, payload).map_err(|e| format!("Cannot write recovery draft file: {e}"))?;
    fs::rename(&tmp, &path).map_err(|e| format!("Cannot commit recovery draft file: {e}"))?;
    Ok(())
}

pub fn clear_drafts(root: &Path) {
    let path = recovery_file(root);
    let _ = fs::remove_file(path);
}

pub fn restore_tab(id: u64, draft: SavedDraft) -> DraftTab {
    let mut tab = DraftTab::new(id);
    tab.capability_path = draft.capability_path;
    tab.source = draft.source;
    tab.baseline = draft.baseline;
    tab.contract_path = draft.contract_path;
    tab.inputs = draft
        .non_sensitive_inputs
        .into_iter()
        .map(|saved| Input {
            parameter: Parameter {
                name: saved.name,
                kind: saved.kind,
                sensitive: false,
            },
            text: saved.text,
            currency: saved.currency,
            boolean: saved.boolean,
        })
        .collect();
    match Document::from_compiled_source(&tab.source) {
        Ok(document) => {
            tab.editor = Some(document);
            tab.editor_stale = false;
        }
        Err(error) => {
            if let Ok(baseline_doc) = Document::from_compiled_source(&tab.baseline) {
                tab.editor = Some(baseline_doc);
                tab.editor_stale = true;
            }
            tab.editor_error = format!(
                "Raw JSON has syntax or schema errors; structured forms are read-only until JSON parses cleanly: {error}"
            );
        }
    }
    tab
}
