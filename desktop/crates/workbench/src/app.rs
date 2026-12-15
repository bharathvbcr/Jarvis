use crate::anchor_studio::{AnchorStudio, StudioAction, StudioMode};
use crate::dialog::{
    DialogFuture, DialogRequest, DialogRunner, FileFilter, RfdDialogRunner, repaint_waker,
};
use crate::editor::{PixelPoint, PixelRect, VisualAnchor, rect_ui};
use crate::gates::{
    self, ActionGate, AssistedRecoveryGateInput, HumanActionGateInput, StartDiscoveryGateInput,
    StartRunGateInput,
};
use crate::model::{
    Action, Capability, Control, DiscoveryStatus, DoctorReport, Entry, EvidenceReport, Input,
    InputsProfile, Node, Observation, Payload, PermissionState, PromotionHistory, Reconciliation,
    Record, RunList, RunSnapshot, RunSummary, State, TimelineFacets, TraceJournal, TraceReplay,
    VisualMatch, revision_diff,
};
use crate::picker::{
    ObservedFrameCache, TreeItem, hit_test_pixel, node_pixel_box, pixel_box_to_screen_rect,
    screen_pos_to_pixel, suggest_target_key,
};
use crate::present::{
    actor_label, humanize_token, job_status_label, op_label, phase_label, platform_label,
    qualification_label, record_kind_label, record_stage_label, short_sha, typed_value_summary,
    verdict_label,
};
use crate::session::EditorSession;
use crate::timeline_cache::{AccessibilityDiffCache, LiveTimelineViewModel, OfflineTraceViewModel};
use crate::timeline_stepper::{
    FrameSlot, TimelineStepper, default_frame_slot, facet_combo_box, frame_slot_switcher_ui,
    resolve_frame_id, state_diff_ui,
};
use crate::transport::{
    Backend, Frame, MAX_PENDING, Message, Request, Response, StderrBuffer, redact_stderr_line,
};
use eframe::egui;
use jarvis_desktop_ui::editable_text;
use serde::Deserialize;
use serde_json::{Map, Value, json};
use std::collections::{BTreeMap, BTreeSet, HashSet, VecDeque};
use std::io::Read;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::mpsc::{self, Receiver, TryRecvError};
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};
use std::time::{Duration, Instant};

const CAPABILITY_JSON_FILTERS: &[FileFilter] = &[FileFilter {
    name: "Capability JSON",
    extensions: &["json"],
}];
const CONTRACT_JSON_FILTERS: &[FileFilter] = &[FileFilter {
    name: "Acceptance contract JSON",
    extensions: &["json"],
}];
const ZIP_FILTERS: &[FileFilter] = &[FileFilter {
    name: "ZIP archive",
    extensions: &["zip"],
}];

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum DialogTarget {
    BackendBinary,
    WorkspaceRoot,
    CapabilityPath,
    ContractPath,
    ExportPath,
    TracePath,
}

struct ActiveDialog {
    target: DialogTarget,
    future: DialogFuture,
}

const MAX_RECORDS: usize = 4096;
const MAX_EXPIRED_REQUESTS: usize = 64;
const MAX_LOG_DRAWER_LINES: usize = 200;
const MAX_DURABLE_LOG_OUTPUT_BYTES: usize = 2 * 1024 * 1024;

#[derive(Clone, Copy, PartialEq, Eq)]
enum OpClass {
    ReadOnly,
    BackgroundJob,
    Mutating,
}

fn classify_op(op: &str) -> OpClass {
    match op {
        "jarvis.catalog.list"
        | "jarvis.catalog.history"
        | "jarvis.capability.read"
        | "jarvis.run.list"
        | "jarvis.run.get"
        | "jarvis.discovery.get"
        | "jarvis.intervention.list"
        | "jarvis.inputs.list-keys"
        | "jarvis.inputs.get"
        | "jarvis.job.get"
        | "jarvis.job.cancel"
        | "jarvis.trace.load"
        | "jarvis.trace.replay"
        | "jarvis.codegen" => OpClass::ReadOnly,
        "jarvis.doctor"
        | "jarvis.evidence.verify"
        | "jarvis.frame.get"
        | "jarvis.evidence.export"
        | "jarvis.anchor.create" => OpClass::BackgroundJob,
        _ => OpClass::Mutating,
    }
}

const TIMELINE_PAGE_SIZE: usize = 200;

#[derive(Clone, Default, PartialEq, Eq)]
struct TimelineFilter {
    query: String,
    kind: String,
    stage: String,
    actor: String,
    epoch: String,
    refusals_only: bool,
    offset: usize,
}

impl TimelineFilter {
    fn is_filtered(&self) -> bool {
        !self.query.trim().is_empty()
            || !self.kind.trim().is_empty()
            || !self.stage.trim().is_empty()
            || !self.actor.trim().is_empty()
            || !self.epoch.trim().is_empty()
            || self.refusals_only
    }

    fn parsed_epoch(&self) -> Result<Option<u64>, String> {
        let trimmed = self.epoch.trim();
        if trimmed.is_empty() {
            Ok(None)
        } else {
            trimmed
                .parse::<u64>()
                .map(Some)
                .map_err(|_| "Epoch filter must be a non-negative integer.".into())
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum Tab {
    Catalog,
    Editor,
    Inputs,
    Run,
    Bindings,
    Discovery,
    Diagnostics,
    Evidence,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum LogSource {
    Durable,
    Stderr,
}

pub enum BackendLifecycle {
    Unconfigured {
        reason: String,
    },
    Connecting {
        backend: Backend,
    },
    Connected {
        backend: Backend,
    },
    Disconnected {
        reason: String,
        exit_code: Option<i32>,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct InterruptedRun {
    pub run_id: String,
    pub evidence_dir: String,
}

struct DurableLogsSnapshot {
    dir: String,
    enabled: bool,
    lines: Vec<String>,
}

#[derive(Deserialize)]
struct DurableLogsReport {
    #[serde(default)]
    dir: String,
    #[serde(default)]
    enabled: bool,
    tail: Option<DurableLogsTail>,
}

#[derive(Deserialize)]
struct DurableLogsTail {
    #[serde(default)]
    lines: Vec<String>,
}

#[derive(Clone)]
enum PendingTransition {
    OpenCatalogEntry(Entry, Tab),
    LoadExample { subaccount: bool },
    LoadCapabilityPath(String),
    ReviewDiscoveredEntry(Entry),
    CloseWindow,
}

impl PendingTransition {
    fn description(&self) -> String {
        match self {
            Self::OpenCatalogEntry(entry, _) => {
                format!("open capability {} / {}", entry.id, entry.revision)
            }
            Self::LoadExample { subaccount: false } => "load the balance example".into(),
            Self::LoadExample { subaccount: true } => "load the subaccount example".into(),
            Self::LoadCapabilityPath(path) => format!("load capability from {path}"),
            Self::ReviewDiscoveredEntry(entry) => {
                format!(
                    "review discovered revision {} / {}",
                    entry.id, entry.revision
                )
            }
            Self::CloseWindow => "close the workbench window".into(),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum EditorMode {
    Structured,
    RawJson,
}

#[derive(Clone, Default)]
enum AsyncResult<T> {
    #[default]
    Idle,
    Loading {
        status: String,
        previous: Option<T>,
    },
    Loaded(T),
    Failed {
        error: String,
        previous: Option<T>,
    },
}

impl<T> AsyncResult<T> {
    fn value(&self) -> Option<&T> {
        match self {
            Self::Loaded(value) => Some(value),
            Self::Loading { previous, .. } | Self::Failed { previous, .. } => previous.as_ref(),
            Self::Idle => None,
        }
    }

    #[cfg(test)]
    fn loaded(&self) -> Option<&T> {
        match self {
            Self::Loaded(value) => Some(value),
            _ => None,
        }
    }

    #[cfg(test)]
    fn is_loading(&self) -> bool {
        matches!(self, Self::Loading { .. })
    }

    fn take_previous(&mut self) -> Option<T> {
        match std::mem::replace(self, Self::Idle) {
            Self::Loaded(value) => Some(value),
            Self::Loading { previous, .. } | Self::Failed { previous, .. } => previous,
            Self::Idle => None,
        }
    }

    fn begin_loading(&mut self, status: impl Into<String>) {
        let previous = self.take_previous();
        *self = Self::Loading {
            status: status.into(),
            previous,
        };
    }

    fn set_loaded(&mut self, value: T) {
        *self = Self::Loaded(value);
    }

    fn set_failed(&mut self, error: impl Into<String>) {
        let previous = self.take_previous();
        *self = Self::Failed {
            error: error.into(),
            previous,
        };
    }

    fn reset(&mut self) {
        *self = Self::Idle;
    }
}

fn async_status_ui<T>(ui: &mut egui::Ui, result: &AsyncResult<T>) {
    match result {
        AsyncResult::Loading { status, .. } => {
            ui.horizontal(|ui| {
                ui.spinner();
                ui.label(status);
            });
        }
        AsyncResult::Failed { error, .. } => {
            ui.colored_label(egui::Color32::from_rgb(180, 40, 35), error);
        }
        AsyncResult::Idle | AsyncResult::Loaded(_) => {}
    }
}

struct Pending {
    op: String,
    subject: String,
    sent: Instant,
    source: Option<String>,
    cursor: usize,
    paged: bool,
    offset: usize,
    run_binding: Option<String>,
}

struct Job {
    original: Pending,
    next_poll: Instant,
    status: String,
}

#[derive(Deserialize)]
struct JobReply {
    job_id: String,
    operation: String,
    status: String,
    result: Option<Value>,
    error: Option<String>,
}

pub struct Workbench {
    lifecycle: BackendLifecycle,
    generation: u64,
    backend_path: PathBuf,
    root: PathBuf,
    backend_path_input: String,
    root_path_input: String,
    stderr: Arc<StderrBuffer>,
    last_exit_code: Option<Arc<Mutex<Option<i32>>>>,
    interrupted_run: Option<InterruptedRun>,
    logs_open: bool,
    log_source: LogSource,
    durable_logs: Vec<String>,
    durable_log_dir: String,
    durable_log_enabled: Option<bool>,
    durable_log_error: String,
    durable_log_loading: bool,
    durable_log_rx: Option<Receiver<Result<DurableLogsSnapshot, String>>>,
    ops: BTreeSet<String>,
    next: u64,
    pending: BTreeMap<String, Pending>,
    expired_requests: VecDeque<String>,
    jobs: BTreeMap<String, Job>,
    tab: Tab,
    notice: String,
    error: String,
    entries: Vec<Entry>,
    history: AsyncResult<Payload<PromotionHistory>>,
    selected_id: String,
    session: EditorSession,
    pending_transition: Option<PendingTransition>,
    allow_close: bool,
    selected_catalog: Option<(String, String)>,
    editor_mode: EditorMode,
    compiled_source: String,
    compiler_error: String,
    capability: Option<Capability>,
    digest: String,
    capability_path: String,
    compiled_path: String,
    contract_path: String,
    inputs: Vec<Input>,
    tenant: String,
    pid: String,
    assisted: bool,
    run_assisted: bool,
    run_id: String,
    run: Option<RunSnapshot>,
    last_active_run: bool,
    launcher_force_open: Option<bool>,
    run_list: RunList,
    run_list_updated: Option<Instant>,
    next_list_poll: Instant,
    snapshot_valid: bool,
    records: Vec<Record>,
    timeline_facets: Option<TimelineFacets>,
    live_timeline: LiveTimelineViewModel,
    diff_cache: AccessibilityDiffCache,
    total_records: usize,
    matched_records: usize,
    records_offset: usize,
    timeline_paged: bool,
    timeline_filter: TimelineFilter,
    selected_record: Option<usize>,
    frame_slot: FrameSlot,
    next_poll: Instant,
    control_pending: Option<(u64, u64, String)>,
    selected_node: String,
    picked_node_id: Option<String>,
    hovered_node_id: Option<String>,
    pick_target_key: String,
    tree_search: String,
    human_kind: String,
    human_text: String,
    displayed_observation: Option<Arc<Observation>>,
    frame_cache: ObservedFrameCache,
    desired_frame: Option<(String, String)>,
    texture: Option<(String, egui::TextureHandle)>,
    image_error: String,
    anchor_key: String,
    anchor_crop: PixelRect,
    anchor_search: PixelRect,
    anchor_click: PixelPoint,
    approval_drawer_open: bool,
    anchor_studio: Option<AnchorStudio>,
    doctor: AsyncResult<Payload<DoctorReport>>,
    doctor_refresh_needed: bool,
    evidence: AsyncResult<Payload<EvidenceReport>>,
    export_path: String,
    trace_path: String,
    trace_journal: AsyncResult<Payload<TraceJournal>>,
    trace_replay: AsyncResult<Payload<TraceReplay>>,
    trace_selected_step: Option<usize>,
    trace_filter_kind: String,
    trace_filter_query: String,
    offline_timeline: OfflineTraceViewModel,
    generated: String,
    package_name: String,
    key: String,
    discovery_task: String,
    discovery_member: String,
    discovery_subaccount: String,
    discovery_id: String,
    discovery_records: Vec<Value>,
    discovery: AsyncResult<Payload<DiscoveryStatus>>,
    discovery_finished: bool,
    inputs_profiles: Vec<InputsProfile>,
    selected_inputs_app: String,
    stored_input_keys: BTreeSet<String>,
    inputs_drafts: BTreeMap<String, String>,
    dialog_runner: Box<dyn DialogRunner>,
    active_dialog: Option<ActiveDialog>,
}

impl Workbench {
    fn base(lifecycle: BackendLifecycle, backend_path: PathBuf, root: PathBuf) -> Self {
        let backend_path_input = backend_path.display().to_string();
        let root_path_input = root.display().to_string();
        Self {
            lifecycle,
            generation: 0,
            backend_path,
            root,
            backend_path_input,
            root_path_input,
            stderr: Arc::new(StderrBuffer::new()),
            last_exit_code: None,
            interrupted_run: None,
            logs_open: false,
            log_source: LogSource::Durable,
            durable_logs: Vec::new(),
            durable_log_dir: String::new(),
            durable_log_enabled: None,
            durable_log_error: String::new(),
            durable_log_loading: false,
            durable_log_rx: None,
            ops: BTreeSet::new(),
            next: 0,
            pending: BTreeMap::new(),
            expired_requests: VecDeque::new(),
            jobs: BTreeMap::new(),
            tab: Tab::Catalog,
            notice: String::new(),
            error: String::new(),
            entries: Vec::new(),
            history: AsyncResult::Idle,
            selected_id: String::new(),
            session: EditorSession::new(),
            pending_transition: None,
            allow_close: false,
            selected_catalog: None,
            editor_mode: EditorMode::Structured,
            compiled_source: String::new(),
            compiler_error: String::new(),
            capability: None,
            digest: String::new(),
            capability_path: String::new(),
            compiled_path: String::new(),
            contract_path: String::new(),
            inputs: Vec::new(),
            tenant: "north".into(),
            pid: String::new(),
            assisted: false,
            run_assisted: false,
            run_id: String::new(),
            run: None,
            last_active_run: false,
            launcher_force_open: None,
            run_list: RunList::default(),
            run_list_updated: None,
            next_list_poll: Instant::now(),
            snapshot_valid: false,
            records: Vec::new(),
            timeline_facets: None,
            live_timeline: LiveTimelineViewModel::default(),
            diff_cache: AccessibilityDiffCache::default(),
            total_records: 0,
            matched_records: 0,
            records_offset: 0,
            timeline_paged: false,
            timeline_filter: TimelineFilter::default(),
            selected_record: None,
            frame_slot: FrameSlot::Current,
            next_poll: Instant::now(),
            control_pending: None,
            selected_node: String::new(),
            picked_node_id: None,
            hovered_node_id: None,
            pick_target_key: String::new(),
            tree_search: String::new(),
            human_kind: "press".into(),
            human_text: String::new(),
            displayed_observation: None,
            frame_cache: ObservedFrameCache::new(),
            desired_frame: None,
            texture: None,
            image_error: String::new(),
            anchor_key: "visual_target".into(),
            anchor_crop: PixelRect {
                x: 0,
                y: 0,
                width: 32,
                height: 32,
            },
            anchor_search: PixelRect {
                x: 0,
                y: 0,
                width: 256,
                height: 256,
            },
            anchor_click: PixelPoint { x: 16, y: 16 },
            approval_drawer_open: false,
            anchor_studio: None,
            doctor: AsyncResult::Idle,
            doctor_refresh_needed: false,
            evidence: AsyncResult::Idle,
            export_path: String::new(),
            trace_path: String::new(),
            trace_journal: AsyncResult::Idle,
            trace_replay: AsyncResult::Idle,
            trace_selected_step: None,
            trace_filter_kind: String::new(),
            trace_filter_query: String::new(),
            offline_timeline: OfflineTraceViewModel::default(),
            generated: String::new(),
            package_name: "capability".into(),
            key: String::new(),
            discovery_task: String::new(),
            discovery_member: "M-1001".into(),
            discovery_subaccount: String::new(),
            discovery_id: String::new(),
            discovery_records: Vec::new(),
            discovery: AsyncResult::Idle,
            discovery_finished: true,
            inputs_profiles: Vec::new(),
            selected_inputs_app: String::new(),
            stored_input_keys: BTreeSet::new(),
            inputs_drafts: BTreeMap::new(),
            dialog_runner: Box::new(RfdDialogRunner),
            active_dialog: None,
        }
    }

    pub fn new(backend: Backend, backend_path: PathBuf, root: PathBuf) -> Self {
        let stderr = backend.stderr();
        let exit_code = backend.exit_code_handle();
        let mut app = Self::base(BackendLifecycle::Connecting { backend }, backend_path, root);
        app.generation = 1;
        app.stderr = stderr;
        app.last_exit_code = Some(exit_code);
        app.notice = "Connecting to the local backend…".into();
        app.request("hello", json!({"protocol":1,"host":"jarvis-workbench"}), "");
        app
    }

    pub fn from_launch(args: Vec<String>, executable: Option<PathBuf>) -> Self {
        let (raw_backend, raw_root) = extract_raw_path_args(&args);
        let resolved = match executable.as_deref() {
            Some(exe) => resolve_paths(&args, exe),
            None => Err("Cannot determine executable location; pass --root and --backend".into()),
        };
        match resolved {
            Ok((backend_path, root)) => match Backend::spawn(&backend_path, &root) {
                Ok(backend) => Self::new(backend, backend_path, root),
                Err(error) => {
                    let mut app = Self::base(
                        BackendLifecycle::Disconnected {
                            reason: error.clone(),
                            exit_code: None,
                        },
                        backend_path,
                        root,
                    );
                    app.tab = Tab::Diagnostics;
                    app.notice = "Backend failed to start. Verify paths and launch again.".into();
                    app.error = error;
                    app
                }
            },
            Err(error) => {
                let mut app = Self::base(
                    BackendLifecycle::Unconfigured {
                        reason: error.clone(),
                    },
                    PathBuf::from(&raw_backend),
                    PathBuf::from(&raw_root),
                );
                app.backend_path_input = raw_backend;
                app.root_path_input = raw_root;
                app.tab = Tab::Diagnostics;
                app.notice =
                    "Configure local backend binary and workspace root paths to launch.".into();
                app.error = error;
                app
            }
        }
    }

    pub fn is_connected(&self) -> bool {
        matches!(self.lifecycle, BackendLifecycle::Connected { .. })
    }

    fn backend(&self) -> Option<&Backend> {
        match &self.lifecycle {
            BackendLifecycle::Connecting { backend } | BackendLifecycle::Connected { backend } => {
                Some(backend)
            }
            BackendLifecycle::Unconfigured { .. } | BackendLifecycle::Disconnected { .. } => None,
        }
    }

    fn lifecycle_label(&self) -> &'static str {
        match &self.lifecycle {
            BackendLifecycle::Unconfigured { .. } => "Unconfigured",
            BackendLifecycle::Connecting { .. } => "Connecting",
            BackendLifecycle::Connected { .. } => "Connected",
            BackendLifecycle::Disconnected { .. } => "Disconnected",
        }
    }

    fn capture_interrupted_run(&mut self) {
        if self.run_id.is_empty() || self.run.as_ref().is_some_and(|r| r.finished) {
            return;
        }
        let evidence_dir = self
            .run
            .as_ref()
            .map(|r| r.evidence_dir.clone())
            .filter(|dir| !dir.is_empty())
            .or_else(|| {
                self.run_list
                    .runs
                    .iter()
                    .find(|r| r.run_id == self.run_id)
                    .map(|r| r.evidence_dir.clone())
                    .filter(|dir| !dir.is_empty())
            })
            .unwrap_or_default();
        self.interrupted_run = Some(InterruptedRun {
            run_id: self.run_id.clone(),
            evidence_dir,
        });
    }

    fn disconnect(&mut self, reason: String, exit_code: Option<i32>) {
        let crashed_during_startup = matches!(self.lifecycle, BackendLifecycle::Connecting { .. });
        self.capture_interrupted_run();
        let code = exit_code.or_else(|| self.backend().and_then(Backend::exit_code));
        if let Some(backend) = self.backend() {
            backend.stop();
        }
        self.pending.clear();
        self.expired_requests.clear();
        self.jobs.clear();
        self.desired_frame = None;
        self.ops.clear();
        self.fail_loading_results(&reason);
        self.lifecycle = BackendLifecycle::Disconnected {
            reason: reason.clone(),
            exit_code: code,
        };
        if crashed_during_startup {
            self.tab = Tab::Diagnostics;
            self.logs_open = true;
            self.log_source = LogSource::Stderr;
        }
        self.notice = "Backend stopped. Reconnect to start a fresh backend session.".into();
        self.error = match code {
            Some(c) if !reason.contains("exit code") => {
                format!("{reason} (exit code {c}). Pending actions have uncertain outcomes.")
            }
            _ => reason,
        };
    }

    fn attach_new_backend(&mut self, backend: Backend, backend_path: PathBuf, root: PathBuf) {
        self.capture_interrupted_run();
        if let Some(old) = self.backend() {
            old.stop();
        }
        self.generation = self.generation.saturating_add(1);
        self.reset_session_state();
        self.backend_path = backend_path;
        self.root = root;
        self.backend_path_input = self.backend_path.display().to_string();
        self.root_path_input = self.root.display().to_string();
        self.stderr = backend.stderr();
        self.last_exit_code = Some(backend.exit_code_handle());
        self.lifecycle = BackendLifecycle::Connecting { backend };
        self.notice = "Connecting to the local backend…".into();
        self.error.clear();
        self.request("hello", json!({"protocol":1,"host":"jarvis-workbench"}), "");
    }

    fn launch_backend_from_inputs(&mut self) {
        let backend_raw = self.backend_path_input.trim();
        let root_raw = self.root_path_input.trim();
        if backend_raw.is_empty() || root_raw.is_empty() {
            self.error = "Both backend binary path and workspace root are required.".into();
            return;
        }
        let backend_path = match PathBuf::from(backend_raw).canonicalize() {
            Ok(path) if path.is_file() => path,
            Ok(_) => {
                self.error = "Backend binary path must point to a file.".into();
                return;
            }
            Err(err) => {
                self.error = format!("Invalid backend binary path: {err}");
                return;
            }
        };
        let root = match PathBuf::from(root_raw).canonicalize() {
            Ok(path) if path.is_dir() => path,
            Ok(_) => {
                self.error = "Workspace root must point to a directory.".into();
                return;
            }
            Err(err) => {
                self.error = format!("Invalid workspace root: {err}");
                return;
            }
        };
        match Backend::spawn(&backend_path, &root) {
            Ok(backend) => self.attach_new_backend(backend, backend_path, root),
            Err(error) => {
                self.lifecycle = BackendLifecycle::Disconnected {
                    reason: error.clone(),
                    exit_code: None,
                };
                self.notice = "Backend failed to start. Verify paths and launch again.".into();
                self.error = error;
            }
        }
    }

    fn refresh_durable_logs(&mut self) {
        if self.durable_log_loading {
            return;
        }
        let candidate = if !self.backend_path_input.trim().is_empty() {
            PathBuf::from(self.backend_path_input.trim())
        } else {
            self.backend_path.clone()
        };
        if candidate.as_os_str().is_empty() || !candidate.is_file() {
            self.durable_log_error =
                "Configure a valid backend binary path to load durable logs.".into();
            return;
        }
        let (tx, rx) = mpsc::sync_channel(1);
        self.durable_log_loading = true;
        self.durable_log_error.clear();
        self.durable_log_rx = Some(rx);
        std::thread::spawn(move || {
            let result = load_durable_logs(&candidate);
            let _ = tx.try_send(result);
        });
    }

    fn open_logs_drawer(&mut self, prefer_stderr: bool) {
        self.logs_open = true;
        if prefer_stderr && !self.stderr.is_empty() {
            self.log_source = LogSource::Stderr;
        }
        if self.log_source == LogSource::Durable
            && self.durable_logs.is_empty()
            && !self.durable_log_loading
        {
            self.refresh_durable_logs();
        }
    }

    fn busy(&self, op: &str) -> bool {
        self.pending.values().any(|p| p.op == op)
            || self.jobs.values().any(|job| job.original.op == op)
    }

    fn record_expired_request(&mut self, id: String) {
        if self.expired_requests.iter().any(|existing| existing == &id) {
            return;
        }
        if self.expired_requests.len() >= MAX_EXPIRED_REQUESTS {
            self.expired_requests.pop_front();
        }
        self.expired_requests.push_back(id);
    }

    fn reset_session_state(&mut self) {
        self.ops.clear();
        self.pending.clear();
        self.expired_requests.clear();
        self.jobs.clear();
        self.desired_frame = None;
        self.run_assisted = false;
        self.run_id.clear();
        self.run = None;
        self.run_list = RunList::default();
        self.run_list_updated = None;
        self.next_list_poll = Instant::now();
        self.snapshot_valid = false;
        self.records.clear();
        self.timeline_facets = None;
        self.live_timeline.clear();
        self.diff_cache.clear();
        self.total_records = 0;
        self.selected_record = None;
        self.frame_slot = FrameSlot::Current;
        self.next_poll = Instant::now();
        self.control_pending = None;
        self.selected_node.clear();
        self.human_text.clear();
        self.displayed_observation = None;
        self.frame_cache.clear();
        self.texture = None;
        self.image_error.clear();
        self.doctor.reset();
        self.doctor_refresh_needed = false;
        self.evidence.reset();
        self.discovery_id.clear();
        self.discovery_records.clear();
        self.discovery.reset();
        self.discovery_finished = true;
    }

    fn cancel_job(&mut self, job_id: &str, timed_out: bool) {
        let Some(job) = self.jobs.remove(job_id) else {
            return;
        };
        let stale_polls: Vec<String> = self
            .pending
            .iter()
            .filter(|(_, p)| p.op == "jarvis.job.get" && p.subject == job_id)
            .map(|(id, _)| id.clone())
            .collect();
        for req_id in stale_polls {
            self.pending.remove(&req_id);
            self.record_expired_request(req_id);
        }
        let abandoned = if timed_out {
            format!("{} exceeded its 45s deadline.", op_label(&job.original.op))
        } else {
            format!("{} was cancelled.", op_label(&job.original.op))
        };
        self.fail_async_op(&job.original.op, &job.original.subject, &abandoned);
        if self.is_connected() && self.ops.contains("jarvis.job.cancel") {
            let sent = self.request("jarvis.job.cancel", json!({"id": job_id}), job_id);
            if sent {
                self.notice = if timed_out {
                    format!(
                        "{} exceeded its 45s deadline; cancellation requested.",
                        job.original.op
                    )
                } else {
                    format!("Cancelling {}…", job.original.op)
                };
            }
        }
    }

    fn action_button(
        &self,
        ui: &mut egui::Ui,
        label: &str,
        busy_label: &str,
        op: &str,
        extra_enabled: bool,
    ) -> bool {
        if self.busy(op) {
            ui.horizontal(|ui| {
                ui.spinner();
                ui.add_enabled(false, egui::Button::new(busy_label));
            });
            return false;
        }
        let enabled = self.is_connected() && self.pending.len() < MAX_PENDING && extra_enabled;
        ui.add_enabled(enabled, egui::Button::new(label)).clicked()
    }

    fn gated_action_button(
        &self,
        ui: &mut egui::Ui,
        label: &str,
        busy_label: &str,
        op: &str,
        gate: &ActionGate,
    ) -> bool {
        if self.busy(op) {
            ui.horizontal(|ui| {
                ui.spinner();
                ui.add_enabled(false, egui::Button::new(busy_label));
            });
            return false;
        }
        let available = self.is_connected() && self.pending.len() < MAX_PENDING;
        gates::gated_button_in_row(ui, label, gate, available).clicked()
    }

    fn fail_async_op(&mut self, op: &str, subject: &str, error: &str) {
        match op {
            "jarvis.catalog.history" => self.history.set_failed(error),
            "jarvis.doctor" => self.doctor.set_failed(error),
            "jarvis.evidence.verify" if subject == self.run_id => {
                self.evidence.set_failed(error);
            }
            "jarvis.trace.load" => self.trace_journal.set_failed(error),
            "jarvis.trace.replay" => self.trace_replay.set_failed(error),
            "jarvis.discovery.start" | "jarvis.discovery.get" => {
                self.discovery.set_failed(error);
            }
            _ => {}
        }
    }

    fn fail_loading_results(&mut self, error: &str) {
        fn fail<T>(field: &mut AsyncResult<T>, error: &str) {
            if matches!(field, AsyncResult::Loading { .. }) {
                field.set_failed(error);
            }
        }
        fail(&mut self.history, error);
        fail(&mut self.doctor, error);
        fail(&mut self.evidence, error);
        fail(&mut self.trace_journal, error);
        fail(&mut self.trace_replay, error);
        fail(&mut self.discovery, error);
    }

    fn next_repaint_delay(&self, now: Instant) -> Option<Duration> {
        let animating = !self.pending.is_empty()
            || self.desired_frame.is_some()
            || self.durable_log_rx.is_some()
            || self.active_dialog.is_some()
            || self.session.has_pending_raw_edit()
            || matches!(self.lifecycle, BackendLifecycle::Connecting { .. })
            || matches!(
                self.lifecycle,
                BackendLifecycle::Disconnected {
                    exit_code: None,
                    ..
                }
            ) && self.last_exit_code.is_some();
        if animating {
            return Some(Duration::from_millis(100));
        }
        if !self.is_connected() {
            return None;
        }
        let mut earliest: Option<Instant> = None;
        let mut consider = |deadline: Instant| {
            earliest = Some(earliest.map_or(deadline, |current| current.min(deadline)));
        };
        for job in self.jobs.values() {
            consider(job.next_poll);
        }
        let needs_run_poll = !self.run_id.is_empty()
            && self.run.as_ref().is_none_or(|r| {
                !r.finished || (!self.timeline_paged && self.records.len() < self.total_records)
            });
        let needs_discovery_poll = !self.discovery_id.is_empty() && !self.discovery_finished;
        if needs_run_poll || needs_discovery_poll {
            consider(self.next_poll);
        }
        if self.ops.contains("jarvis.run.list") {
            consider(self.next_list_poll);
        }
        earliest.map(|deadline| deadline.saturating_duration_since(now))
    }

    fn request(&mut self, op: &str, params: Value, subject: &str) -> bool {
        let can_send = if op == "hello" {
            matches!(
                self.lifecycle,
                BackendLifecycle::Connecting { .. } | BackendLifecycle::Connected { .. }
            )
        } else {
            self.is_connected() && self.ops.contains(op)
        };
        if !can_send {
            self.error = if op == "hello" {
                "Backend is not running.".into()
            } else if !self.is_connected() {
                "Backend is not connected; reconnect before submitting operations.".into()
            } else {
                format!("The connected backend does not support {}.", op_label(op))
            };
            return false;
        }
        let duplicate = if op == "jarvis.job.cancel" {
            self.pending
                .values()
                .any(|p| p.op == op && p.subject == subject)
        } else {
            self.busy(op)
        };
        if self.pending.len() >= MAX_PENDING || duplicate {
            self.error = "A matching request is already pending or the queue is full.".into();
            return false;
        }
        self.next += 1;
        let id = format!("workbench-{}", self.next);
        let source = matches!(op, "jarvis.capability.compile" | "jarvis.anchor.create")
            .then(|| self.session.source.clone());
        let run_binding = params
            .get("run_id")
            .and_then(Value::as_str)
            .map(str::to_owned);
        let paged = op == "jarvis.run.get"
            && (params.get("offset").is_some()
                || params.get("limit").is_some()
                || params.get("query").is_some()
                || params.get("kind").is_some()
                || params.get("stage").is_some()
                || params.get("actor").is_some()
                || params.get("epoch").is_some()
                || params.get("refusals_only").is_some());
        let offset = params
            .get("offset")
            .and_then(Value::as_u64)
            .and_then(|n| usize::try_from(n).ok())
            .unwrap_or(0);
        let cursor = params
            .get("cursor_records")
            .and_then(Value::as_u64)
            .and_then(|n| usize::try_from(n).ok())
            .unwrap_or_else(|| {
                if op == "jarvis.discovery.get" {
                    self.discovery_records.len()
                } else {
                    self.records.len()
                }
            });
        let Some(backend) = self.backend() else {
            self.error = "Backend is not running.".into();
            return false;
        };
        match backend.send(Request {
            id: id.clone(),
            op: op.into(),
            params,
        }) {
            Ok(()) => {
                self.pending.insert(
                    id,
                    Pending {
                        op: op.into(),
                        subject: subject.into(),
                        sent: Instant::now(),
                        source,
                        cursor,
                        paged,
                        offset,
                        run_binding,
                    },
                );
                match op {
                    "jarvis.catalog.history" => {
                        self.history.begin_loading("Loading promotion history…");
                    }
                    "jarvis.doctor" => self.doctor.begin_loading("Running doctor…"),
                    "jarvis.evidence.verify" => {
                        self.evidence.begin_loading("Verifying recorded evidence…");
                    }
                    "jarvis.trace.load" => {
                        self.trace_journal.begin_loading("Loading offline trace…")
                    }
                    "jarvis.trace.replay" => {
                        self.trace_replay.begin_loading("Replaying offline trace…");
                    }
                    "jarvis.discovery.start" => {
                        self.discovery.begin_loading("Starting discovery…");
                    }
                    _ => {}
                }
                if !matches!(
                    op,
                    "jarvis.run.get"
                        | "jarvis.run.list"
                        | "jarvis.discovery.get"
                        | "jarvis.job.get"
                        | "jarvis.job.cancel"
                ) {
                    self.error.clear();
                }
                true
            }
            Err(error) => {
                self.error = error;
                false
            }
        }
    }

    fn poll_durable_logs(&mut self) {
        let Some(rx) = self.durable_log_rx.as_ref() else {
            return;
        };
        match rx.try_recv() {
            Ok(Ok(snapshot)) => {
                self.durable_log_dir = snapshot.dir;
                self.durable_log_enabled = Some(snapshot.enabled);
                self.durable_logs = snapshot.lines;
                self.durable_log_error.clear();
                self.durable_log_loading = false;
                self.durable_log_rx = None;
            }
            Ok(Err(error)) => {
                self.durable_log_error = error;
                self.durable_log_loading = false;
                self.durable_log_rx = None;
            }
            Err(TryRecvError::Empty) => {}
            Err(TryRecvError::Disconnected) => {
                self.durable_log_loading = false;
                self.durable_log_rx = None;
            }
        }
    }

    #[cfg(test)]
    fn set_dialog_runner(&mut self, runner: Box<dyn DialogRunner>) {
        self.dialog_runner = runner;
    }

    fn initial_dialog_dir(&self, current_input: &str) -> Option<PathBuf> {
        let trimmed = current_input.trim();
        if !trimmed.is_empty() {
            let path = Path::new(trimmed);
            if path.is_dir() {
                return Some(path.to_path_buf());
            }
            if let Some(parent) = path.parent().filter(|parent| parent.is_dir()) {
                return Some(parent.to_path_buf());
            }
        }
        if self.root.is_dir() {
            Some(self.root.clone())
        } else {
            None
        }
    }

    fn open_dialog(&mut self, target: DialogTarget, ctx: &egui::Context) {
        if self.active_dialog.is_some() {
            return;
        }
        let future = match target {
            DialogTarget::BackendBinary => self.dialog_runner.pick_file(DialogRequest {
                title: "Select Jarvis backend binary",
                directory: self.initial_dialog_dir(&self.backend_path_input),
                file_name: None,
                filters: &[],
            }),
            DialogTarget::WorkspaceRoot => self.dialog_runner.pick_folder(DialogRequest {
                title: "Select workspace root",
                directory: self.initial_dialog_dir(&self.root_path_input),
                file_name: None,
                filters: &[],
            }),
            DialogTarget::CapabilityPath => self.dialog_runner.pick_file(DialogRequest {
                title: "Open capability JSON",
                directory: self.initial_dialog_dir(&self.capability_path),
                file_name: None,
                filters: CAPABILITY_JSON_FILTERS,
            }),
            DialogTarget::ContractPath => self.dialog_runner.pick_file(DialogRequest {
                title: "Select acceptance contract",
                directory: self.initial_dialog_dir(&self.contract_path),
                file_name: None,
                filters: CONTRACT_JSON_FILTERS,
            }),
            DialogTarget::ExportPath => {
                let default_name = Path::new(self.export_path.trim())
                    .file_name()
                    .and_then(|name| name.to_str())
                    .filter(|name| !name.is_empty())
                    .map(str::to_owned)
                    .or_else(|| {
                        if self.run_id.is_empty() {
                            Some("evidence.zip".to_owned())
                        } else {
                            Some(format!("{}-evidence.zip", self.run_id))
                        }
                    });
                self.dialog_runner.save_file(DialogRequest {
                    title: "Export evidence bundle",
                    directory: self.initial_dialog_dir(&self.export_path),
                    file_name: default_name,
                    filters: ZIP_FILTERS,
                })
            }
            DialogTarget::TracePath => self.dialog_runner.pick_file(DialogRequest {
                title: "Select offline trace",
                directory: self.initial_dialog_dir(&self.trace_path),
                file_name: None,
                filters: ZIP_FILTERS,
            }),
        };
        self.active_dialog = Some(ActiveDialog { target, future });
        self.poll_dialog(ctx);
    }

    fn poll_dialog(&mut self, ctx: &egui::Context) {
        let Some(active) = self.active_dialog.as_mut() else {
            return;
        };
        let waker = repaint_waker(ctx);
        let mut task_ctx = Context::from_waker(&waker);
        if let Poll::Ready(selected) = active.future.as_mut().poll(&mut task_ctx) {
            let target = active.target;
            self.active_dialog = None;
            if let Some(path) = selected {
                self.apply_dialog_path(target, path);
            }
        }
    }

    fn apply_dialog_path(&mut self, target: DialogTarget, path: PathBuf) {
        let mut text = path.to_string_lossy().into_owned();
        if target == DialogTarget::ExportPath
            && !text.is_empty()
            && !text.to_lowercase().ends_with(".zip")
        {
            text.push_str(".zip");
        }
        match target {
            DialogTarget::BackendBinary => self.backend_path_input = text,
            DialogTarget::WorkspaceRoot => self.root_path_input = text,
            DialogTarget::CapabilityPath => self.capability_path = text,
            DialogTarget::ContractPath => self.contract_path = text,
            DialogTarget::ExportPath => self.export_path = text,
            DialogTarget::TracePath => self.trace_path = text,
        }
    }

    fn handle_dropped_files(&mut self, ctx: &egui::Context) {
        let dropped: Vec<PathBuf> = ctx.input(|input| {
            input
                .raw
                .dropped_files
                .iter()
                .map(|file| file.path().to_path_buf())
                .collect()
        });
        for path in dropped {
            let ext = path
                .extension()
                .and_then(|value| value.to_str())
                .map(str::to_ascii_lowercase);
            match ext.as_deref() {
                Some("json") => {
                    self.capability_path = path.to_string_lossy().into_owned();
                    self.notice = format!("Dropped capability path: {}", self.capability_path);
                }
                Some("zip") => {
                    self.trace_path = path.to_string_lossy().into_owned();
                    self.notice = format!("Dropped trace path: {}", self.trace_path);
                }
                _ => {}
            }
        }
    }

    fn path_input_row(
        ui: &mut egui::Ui,
        label: &str,
        salt: &str,
        value: &mut String,
        button_label: &str,
        dialog_busy: bool,
    ) -> bool {
        let mut clicked = false;
        ui.push_id(salt, |ui| {
            ui.horizontal(|ui| {
                editable_text(ui, label, salt, value, 4096, false);
                if ui
                    .add_enabled(!dialog_busy, egui::Button::new(button_label))
                    .clicked()
                {
                    clicked = true;
                }
            });
        });
        clicked
    }

    fn poll(&mut self, context: &egui::Context) {
        self.poll_dialog(context);
        self.poll_durable_logs();
        // If we already disconnected before the supervisor finished reaping the child,
        // pick up its exit code once available without blocking the UI thread.
        if let BackendLifecycle::Disconnected {
            reason,
            exit_code: exit_code @ None,
        } = &mut self.lifecycle
            && let Some(code) = self
                .last_exit_code
                .as_ref()
                .and_then(|slot| slot.lock().ok().and_then(|g| *g))
        {
            *exit_code = Some(code);
            if !self.error.is_empty() && !self.error.contains("exit code") {
                self.error = format!(
                    "{reason} (exit code {code}). Pending actions have uncertain outcomes."
                );
            }
        }
        for _ in 0..MAX_PENDING {
            let next_msg = self.backend().map(Backend::poll);
            match next_msg {
                Some(Ok(Message::Reply {
                    response,
                    frame,
                    image_error,
                })) => self.reply(context, response, frame, image_error),
                Some(Ok(Message::Disconnected { reason, exit_code })) => {
                    self.disconnect(reason, exit_code);
                    break;
                }
                Some(Err(TryRecvError::Empty)) | None => break,
                Some(Err(TryRecvError::Disconnected)) => {
                    let was_active = matches!(
                        self.lifecycle,
                        BackendLifecycle::Connecting { .. } | BackendLifecycle::Connected { .. }
                    );
                    if was_active {
                        self.disconnect(
                            "Backend connection ended. Pending actions have uncertain outcomes; reconnect explicitly."
                                .into(),
                            None,
                        );
                    }
                    break;
                }
            }
        }
        let mutating_timeout = self.pending.values().any(|p| {
            classify_op(&p.op) == OpClass::Mutating && p.sent.elapsed() > Duration::from_secs(30)
        });
        if mutating_timeout {
            self.disconnect(
                "Backend request exceeded its deadline. Connection stopped; no operation was retried. Reconcile the run before starting another."
                    .into(),
                None,
            );
        } else {
            let expired_ids: Vec<(String, String, String)> = self
                .pending
                .iter()
                .filter(|(_, p)| {
                    classify_op(&p.op) != OpClass::Mutating
                        && p.sent.elapsed() > Duration::from_secs(30)
                })
                .map(|(id, p)| (id.clone(), p.op.clone(), p.subject.clone()))
                .collect();
            for (id, op, subject) in expired_ids {
                self.pending.remove(&id);
                self.record_expired_request(id);
                if op == "jarvis.run.get" {
                    self.snapshot_valid = false;
                }
                let message = format!(
                    "Request {op} exceeded its 30s deadline and was expired locally; backend remains connected."
                );
                self.fail_async_op(&op, &subject, &message);
                self.error = message;
            }
            let expired_jobs: Vec<String> = self
                .jobs
                .iter()
                .filter(|(_, job)| job.original.sent.elapsed() > Duration::from_secs(45))
                .map(|(id, _)| id.clone())
                .collect();
            if !expired_jobs.is_empty() {
                if self.is_connected() && self.ops.contains("jarvis.job.cancel") {
                    for job_id in expired_jobs {
                        self.cancel_job(&job_id, true);
                    }
                } else {
                    self.disconnect(
                        "Backend job exceeded its deadline. Connection stopped; no operation was retried. Reconcile the run before starting another."
                            .into(),
                        None,
                    );
                }
            }
        }
        self.flush_desired_frame();
        if self.is_connected() && !self.busy("jarvis.job.get") {
            let due = self
                .jobs
                .iter()
                .filter(|(_, job)| job.next_poll <= Instant::now())
                .min_by_key(|(_, job)| job.next_poll)
                .map(|(id, _)| id.clone());
            if let Some(id) = due {
                if let Some(job) = self.jobs.get_mut(&id) {
                    job.next_poll = Instant::now() + Duration::from_millis(600);
                }
                self.request("jarvis.job.get", json!({"id":id}), &id);
            }
        }
        if self.is_connected() && Instant::now() >= self.next_poll {
            self.next_poll = Instant::now() + Duration::from_millis(600);
            if !self.run_id.is_empty()
                && self.run.as_ref().is_none_or(|r| {
                    !r.finished || (!self.timeline_paged && self.records.len() < self.total_records)
                })
                && !self.busy("jarvis.run.get")
            {
                self.request_run_get();
            }
            if !self.discovery_id.is_empty()
                && !self.discovery_finished
                && !self.busy("jarvis.discovery.get")
            {
                let id = self.discovery_id.clone();
                self.request(
                    "jarvis.discovery.get",
                    json!({
                        "run_id": id,
                        "cursor_records": self.discovery_records.len(),
                        "omit_screenshot": true
                    }),
                    &id,
                );
            }
        }
        if self.is_connected()
            && self.ops.contains("jarvis.run.list")
            && Instant::now() >= self.next_list_poll
            && !self.busy("jarvis.run.list")
        {
            self.next_list_poll = Instant::now() + Duration::from_secs(1);
            self.request("jarvis.run.list", json!({}), "");
        }
    }

    fn reply(
        &mut self,
        context: &egui::Context,
        response: Response,
        frame: Option<Frame>,
        image_error: Option<String>,
    ) {
        self.handle_reply(context, response, frame, image_error);
        self.flush_desired_frame();
    }

    fn handle_reply(
        &mut self,
        context: &egui::Context,
        response: Response,
        frame: Option<Frame>,
        image_error: Option<String>,
    ) {
        let Some(pending) = self.pending.remove(&response.id) else {
            if let Some(pos) = self
                .expired_requests
                .iter()
                .position(|id| id == &response.id)
            {
                self.expired_requests.remove(pos);
                return;
            }
            self.disconnect(
                "Received an uncorrelated backend response; connection stopped.".into(),
                None,
            );
            return;
        };
        if matches!(
            pending.op.as_str(),
            "jarvis.run.get"
                | "jarvis.run.control"
                | "jarvis.run.assist"
                | "jarvis.run.assist.cancel"
        ) && !pending.subject.is_empty()
            && pending.subject != self.run_id
        {
            // The user selected another session while this response was in
            // flight. Its state and frame cannot influence the new selection.
            return;
        }
        if !response.ok {
            let failed_job =
                if matches!(pending.op.as_str(), "jarvis.job.get" | "jarvis.job.cancel") {
                    self.jobs.remove(&pending.subject)
                } else {
                    None
                };
            if pending.op == "jarvis.run.get" {
                self.snapshot_valid = false;
            }
            if pending.op == "jarvis.run.control" {
                self.control_pending = None;
            }
            let message = match pending.op.as_str() {
                "jarvis.key.set" => {
                    "Credential configuration was refused. The credential was cleared from the editor."
                        .into()
                }
                "jarvis.inputs.put" => {
                    "Saving the input value was refused. The input field was cleared.".into()
                }
                "jarvis.inputs.delete" => "Deleting the input value was refused.".into(),
                _ => response.error.map_or_else(
                    || "Backend failed without a structured reason.".into(),
                    |e| format!("{}: {}", e.code, e.message),
                ),
            };
            if pending.op == "jarvis.capability.compile" {
                self.compiler_error = message.clone();
            }
            if let Some(job) = failed_job {
                self.fail_async_op(&job.original.op, &job.original.subject, &message);
            } else {
                self.fail_async_op(&pending.op, &pending.subject, &message);
            }
            if pending.op == "hello" {
                self.disconnect(message, None);
            } else {
                self.error = message;
            }
            return;
        }
        let Some(value) = response.result else {
            if pending.op == "jarvis.run.get" {
                self.snapshot_valid = false;
            }
            let message = "Backend success omitted its result.".to_owned();
            self.fail_async_op(&pending.op, &pending.subject, &message);
            if pending.op == "hello" {
                self.disconnect(message, None);
            } else {
                self.error = message;
            }
            return;
        };
        let resolved = self.resolve_job(pending, value);
        let (pending, value) = match resolved {
            Ok(Some(result)) => result,
            Ok(None) => return,
            Err(error) => {
                self.error = error;
                return;
            }
        };
        let result = self.apply_result(&pending, value);
        if let Err(error) = result {
            if pending.op == "jarvis.run.get" {
                self.snapshot_valid = false;
            }
            self.fail_async_op(&pending.op, &pending.subject, &error);
            if pending.op == "hello" {
                self.disconnect(error, None);
            } else {
                self.error = error;
            }
            return;
        }
        let frame_matches = match pending.op.as_str() {
            "jarvis.frame.get" => self.selected_observation_id() == Some(pending.subject.as_str()),
            "jarvis.run.get" => self.selected_record.is_none(),
            _ => true,
        };
        if frame_matches && let Some(error) = image_error {
            self.image_error = error;
        }
        if let Some(frame) = frame {
            let accept = match pending.op.as_str() {
                "jarvis.frame.get" => {
                    self.selected_observation_id() == Some(frame.observation_id.as_str())
                        && self
                            .displayed_observation
                            .as_ref()
                            .is_some_and(|o| o.observation_id == frame.observation_id)
                }
                "jarvis.run.get" => {
                    self.selected_record.is_none()
                        && self
                            .run
                            .as_ref()
                            .and_then(|r| r.observation.as_ref())
                            .is_some_and(|o| o.observation_id == frame.observation_id)
                }
                _ => false,
            };
            if accept {
                let already_loaded = self
                    .texture
                    .as_ref()
                    .is_some_and(|(id, _)| id == &frame.observation_id);
                if !already_loaded {
                    let texture = context.load_texture(
                        format!("sanitized-{}", frame.observation_id),
                        frame.image,
                        egui::TextureOptions::LINEAR,
                    );
                    self.texture = Some((frame.observation_id, texture));
                }
                self.image_error.clear();
            }
        }
    }

    fn selected_observation_id(&self) -> Option<&str> {
        self.selected_record
            .and_then(|index| self.records.get(index))
            .and_then(|record| resolve_frame_id(record, self.frame_slot))
    }

    fn select_timeline_record(&mut self, index: usize) -> Option<String> {
        let record = self.records.get(index)?;
        self.selected_record = Some(index);
        self.frame_slot = default_frame_slot(record);
        self.picked_node_id = None;
        self.hovered_node_id = None;
        if let Some(obs_id) = resolve_frame_id(record, self.frame_slot) {
            Some(obs_id.to_owned())
        } else {
            self.displayed_observation = None;
            self.frame_cache.clear();
            self.texture = None;
            self.desired_frame = None;
            None
        }
    }

    fn loading_frame_id(&self) -> Option<&str> {
        if let Some((run_id, observation_id)) = &self.desired_frame
            && run_id == &self.run_id
            && self.selected_observation_id() == Some(observation_id.as_str())
        {
            return Some(observation_id.as_str());
        }
        let selected_id = self.selected_observation_id()?;
        self.pending
            .values()
            .chain(self.jobs.values().map(|job| &job.original))
            .find(|pending| {
                pending.op == "jarvis.frame.get"
                    && pending.run_binding.as_deref() == Some(self.run_id.as_str())
                    && pending.subject == selected_id
            })
            .map(|pending| pending.subject.as_str())
    }

    fn request_frame(&mut self, observation_id: String) {
        if self.run_id.is_empty() || observation_id.is_empty() {
            return;
        }
        if self.is_connected()
            && self.ops.contains("jarvis.frame.get")
            && (self.busy("jarvis.frame.get") || self.pending.len() >= MAX_PENDING)
        {
            self.desired_frame = Some((self.run_id.clone(), observation_id));
            return;
        }
        self.desired_frame = None;
        let run_id = self.run_id.clone();
        self.request(
            "jarvis.frame.get",
            json!({"run_id": run_id, "observation_id": observation_id}),
            &observation_id,
        );
    }

    fn flush_desired_frame(&mut self) {
        if !self.is_connected()
            || self.busy("jarvis.frame.get")
            || self.pending.len() >= MAX_PENDING
        {
            return;
        }
        let Some((run_id, observation_id)) = self.desired_frame.take() else {
            return;
        };
        if run_id != self.run_id {
            return;
        }
        if self.selected_observation_id() != Some(observation_id.as_str()) {
            return;
        }
        if self
            .displayed_observation
            .as_ref()
            .is_some_and(|o| o.observation_id == observation_id)
            && self
                .texture
                .as_ref()
                .is_some_and(|(id, _)| id == &observation_id)
        {
            return;
        }
        self.request(
            "jarvis.frame.get",
            json!({"run_id": run_id, "observation_id": observation_id}),
            &observation_id,
        );
    }

    fn show_latest_frame(&mut self) {
        self.selected_record = None;
        self.frame_slot = FrameSlot::Current;
        self.displayed_observation = None;
        self.frame_cache.clear();
        self.texture = None;
        self.desired_frame = None;
        self.picked_node_id = None;
        self.hovered_node_id = None;
        self.next_poll = Instant::now();
        if self.is_connected() && !self.run_id.is_empty() && !self.busy("jarvis.run.get") {
            let id = self.run_id.clone();
            self.request(
                "jarvis.run.get",
                json!({"run_id": id, "cursor_records": self.records.len()}),
                &id,
            );
        }
    }

    fn resolve_job(
        &mut self,
        pending: Pending,
        value: Value,
    ) -> Result<Option<(Pending, Value)>, String> {
        if pending.op == "jarvis.job.get" {
            let job = self
                .jobs
                .remove(&pending.subject)
                .ok_or("Received an unknown asynchronous job.")?;
            let reply: JobReply = match decode(value) {
                Ok(reply) => reply,
                Err(error) => {
                    self.fail_async_op(&job.original.op, &job.original.subject, &error);
                    return Err(error);
                }
            };
            if reply.job_id != pending.subject || reply.operation != job.original.op {
                let error = "Asynchronous job identity or operation mismatch.";
                self.fail_async_op(&job.original.op, &job.original.subject, error);
                return Err(error.into());
            }
            return match reply.status.as_str() {
                "pending" | "running" if reply.result.is_none() && reply.error.is_none() => {
                    match job.original.op.as_str() {
                        "jarvis.doctor" => self
                            .doctor
                            .begin_loading(format!("Diagnostics job {}…", reply.status)),
                        "jarvis.evidence.verify" if job.original.subject == self.run_id => {
                            self.evidence.begin_loading(format!(
                                "Evidence verification job {}…",
                                reply.status
                            ));
                        }
                        _ => {}
                    }
                    self.jobs.insert(
                        reply.job_id,
                        Job {
                            status: reply.status,
                            ..job
                        },
                    );
                    Ok(None)
                }
                "succeeded" if reply.error.is_none() => {
                    let result = match reply.result {
                        Some(result) => result,
                        None => {
                            let error = "Completed job omitted its result.";
                            self.fail_async_op(&job.original.op, &job.original.subject, error);
                            return Err(error.into());
                        }
                    };
                    self.notice = format!("{} completed.", op_label(&job.original.op));
                    Ok(Some((job.original, result)))
                }
                "failed" | "cancelled" if reply.result.is_none() => {
                    let error = format!(
                        "{} {}: {}",
                        op_label(&job.original.op),
                        job_status_label(&reply.status),
                        reply
                            .error
                            .unwrap_or_else(|| "No successful result was produced.".into())
                    );
                    self.fail_async_op(&job.original.op, &job.original.subject, &error);
                    Err(error)
                }
                _ => {
                    let error = "Asynchronous job status and result are inconsistent.";
                    self.fail_async_op(&job.original.op, &job.original.subject, error);
                    Err(error.into())
                }
            };
        }
        if matches!(
            pending.op.as_str(),
            "jarvis.doctor"
                | "jarvis.evidence.verify"
                | "jarvis.frame.get"
                | "jarvis.evidence.export"
                | "jarvis.anchor.create"
        ) && value.get("job_id").is_some()
        {
            let id = value
                .get("job_id")
                .and_then(Value::as_str)
                .filter(|id| !id.is_empty() && id.len() <= 128)
                .ok_or("Invalid asynchronous job ID.")?;
            if value.get("status").and_then(Value::as_str) != Some("pending")
                || value
                    .get("operation")
                    .and_then(Value::as_str)
                    .is_some_and(|operation| operation != pending.op)
                || value.get("result").is_some_and(|result| !result.is_null())
                || value.get("error").is_some_and(|error| !error.is_null())
                || !self.ops.contains("jarvis.job.get")
                || self.jobs.len() >= MAX_PENDING
                || self.jobs.contains_key(id)
            {
                return Err(
                    "Asynchronous job receipt is incompatible or exceeds the queue limit.".into(),
                );
            }
            match pending.op.as_str() {
                "jarvis.doctor" => self.doctor.begin_loading("Diagnostics job pending…"),
                "jarvis.evidence.verify" if pending.subject == self.run_id => {
                    self.evidence
                        .begin_loading("Evidence verification job pending…");
                }
                _ => {}
            }
            self.notice = format!(
                "{} · {}",
                op_label(&pending.op),
                job_status_label("pending")
            );
            self.jobs.insert(
                id.into(),
                Job {
                    original: pending,
                    next_poll: Instant::now() + Duration::from_millis(600),
                    status: "pending".into(),
                },
            );
            Ok(None)
        } else {
            Ok(Some((pending, value)))
        }
    }

    fn apply_result(&mut self, pending: &Pending, value: Value) -> Result<(), String> {
        match pending.op.as_str() {
            "hello" => {
                #[derive(Deserialize)]
                struct Hello {
                    protocol: u32,
                    ops: Vec<String>,
                }
                let hello: Hello = decode(value)?;
                if hello.protocol != 1 {
                    return Err("Backend protocol is incompatible; version 1 is required.".into());
                }
                self.ops = hello.ops.into_iter().collect();
                let current = std::mem::replace(
                    &mut self.lifecycle,
                    BackendLifecycle::Unconfigured {
                        reason: String::new(),
                    },
                );
                self.lifecycle = match current {
                    BackendLifecycle::Connecting { backend }
                    | BackendLifecycle::Connected { backend } => {
                        BackendLifecycle::Connected { backend }
                    }
                    other => other,
                };
                self.notice =
                    "Connected · native runs require explicit invocation and approval".into();
                self.request("jarvis.catalog.list", json!({}), "");
                if self.ops.contains("jarvis.inputs.profiles") {
                    self.request("jarvis.inputs.profiles", json!({}), "");
                }
                if self.ops.contains("jarvis.doctor") {
                    self.request("jarvis.doctor", json!({}), "");
                }
            }
            "jarvis.catalog.list" => {
                #[derive(Deserialize)]
                struct Catalog {
                    entries: Vec<Entry>,
                }
                let catalog: Catalog = decode(value)?;
                if catalog.entries.len() > 4096 {
                    return Err("Catalog exceeds 4096 entries.".into());
                }
                self.entries = catalog.entries;
            }
            "jarvis.capability.read" | "jarvis.capability.compile" => {
                #[derive(Deserialize)]
                struct Compiled {
                    capability: Capability,
                    digest: String,
                    source: Option<String>,
                    path: Option<String>,
                }
                let compiled: Compiled = decode(value)?;
                if compiled.capability.schema_version != 1 {
                    return Err("Unsupported capability schema.".into());
                }
                if let Some(submitted) = &pending.source {
                    if submitted != &self.session.source {
                        return Err(
                            "Editor changed while compiling. Compile the current revision again."
                                .into(),
                        );
                    }
                    self.session.sync_compiled_document();
                } else {
                    if pending.subject != self.capability_path {
                        return Err(
                            "Capability path changed while loading; the response was discarded."
                                .into(),
                        );
                    }
                    let source = compiled.source.ok_or("Capability read omitted source")?;
                    if source.len() > 1024 * 1024 {
                        return Err("Capability exceeds 1 MiB.".into());
                    }
                    self.session.load_baseline(source);
                    self.capability_path = pending.subject.clone();
                }
                self.compiled_source = self.session.source.clone();
                self.compiler_error.clear();
                self.digest = compiled.digest;
                if let Some(path) = compiled.path {
                    self.capability_path = path;
                } else if pending.op == "jarvis.capability.compile" && self.session.is_dirty() {
                    self.capability_path.clear();
                }
                self.compiled_path = self.capability_path.clone();
                self.selected_id = compiled.capability.id.clone();
                self.inputs = compiled
                    .capability
                    .parameters
                    .iter()
                    .map(|p| {
                        let mut input = self
                            .inputs
                            .iter()
                            .find(|i| i.parameter.name == p.name && i.parameter.kind == p.kind)
                            .cloned()
                            .unwrap_or(Input {
                                parameter: p.clone(),
                                text: String::new(),
                                currency: "USD".into(),
                                boolean: false,
                            });
                        input.parameter = p.clone();
                        input
                    })
                    .collect();
                self.capability = Some(compiled.capability);
                self.notice = format!("Compiled revision · {}", self.digest);
            }
            "jarvis.catalog.history" => self.history.set_loaded(Payload::from_value(value)),
            "jarvis.run.list" => {
                let list: RunList = decode(value)?;
                let unique: BTreeSet<_> = list.runs.iter().map(|r| r.run_id.as_str()).collect();
                if list.runs.len() > 512
                    || unique.len() != list.runs.len()
                    || unique.contains("")
                    || list.total_runs < list.runs.len()
                    || list.truncated != (list.total_runs > list.runs.len())
                {
                    return Err("Session registry has inconsistent identities or counts.".into());
                }
                self.run_list = list;
                self.run_list_updated = Some(Instant::now());
            }
            "jarvis.anchor.create" => {
                #[derive(Deserialize)]
                struct Created {
                    visual: VisualAnchor,
                }
                if pending.run_binding.as_deref() != Some(self.run_id.as_str()) {
                    return Err("Run selection changed while creating the anchor; the template was discarded.".into());
                }
                if pending.source.as_deref() != Some(self.session.source.as_str()) {
                    return Err("The editor changed while creating the anchor; the returned template was discarded.".into());
                }
                let created: Created = decode(value)?;
                self.session
                    .insert_visual_anchor(&pending.subject, created.visual)?;
                self.compiler_error.clear();
                self.anchor_studio = None;
                self.notice = "Anchor added from the coordinator's sanitized capture. Choose a click step with effect change and compile the edited revision.".into();
                self.tab = Tab::Editor;
            }
            "jarvis.catalog.promote" => {
                self.notice = "Promotion recorded by the catalog.".into();
                self.request("jarvis.catalog.list", json!({}), "");
                let id = self.selected_id.clone();
                self.request("jarvis.catalog.history", json!({"id":id}), &id);
            }
            "jarvis.run.start" => {
                let id: String = value
                    .get("run_id")
                    .and_then(Value::as_str)
                    .filter(|s| !s.is_empty())
                    .ok_or("Run start omitted run_id")?
                    .into();
                self.select_run(id);
                self.next_list_poll = Instant::now();
            }
            "jarvis.run.get" => {
                let total = value
                    .get("total_records")
                    .and_then(Value::as_u64)
                    .and_then(|n| usize::try_from(n).ok());
                let mut snapshot: RunSnapshot = decode(value)?;
                if let Some(matching) = &snapshot.matching
                    && (matching.candidates.len() > 200
                        || matching.total_candidates < matching.candidates.len()
                        || matching.truncated
                            != (matching.total_candidates > matching.candidates.len()))
                {
                    return Err(
                        "Candidate diagnostics have inconsistent displayed/total counts.".into(),
                    );
                }
                if snapshot.run_id != pending.subject || snapshot.run_id != self.run_id {
                    return Err("Received a foreign run snapshot.".into());
                }
                if let Some(reconciliation) = &snapshot.reconciliation
                    && (reconciliation.run_id != snapshot.run_id
                        || reconciliation.session_id != snapshot.state.session_id
                        || reconciliation.acceptance != "incomplete"
                        || !matches!(reconciliation.status.as_str(), "observed" | "unavailable")
                        || (reconciliation.status == "observed"
                            && reconciliation.observation_id.is_empty()))
                {
                    return Err(
                        "Reconciliation report has inconsistent identity or acceptance semantics."
                            .into(),
                    );
                }
                if let Some(previous) = &self.run
                    && (snapshot.state.epoch < previous.state.epoch
                        || snapshot.program_generation < previous.program_generation
                        || (snapshot.program_generation == previous.program_generation
                            && snapshot.state.sequence < previous.state.sequence))
                {
                    return Err("Run snapshot regressed; stale controls remain disabled.".into());
                }
                let is_paged = pending.paged
                    || snapshot.matched_records.is_some()
                    || snapshot.offset.is_some();
                if is_paged {
                    if snapshot.records.len() > MAX_RECORDS {
                        return Err(
                            "Timeline page exceeds 4096 records; results were not silently truncated."
                                .into(),
                        );
                    }
                    let total_count = total.unwrap_or(snapshot.records.len());
                    let matched_count = snapshot.matched_records.unwrap_or(total_count);
                    let offset = snapshot.offset.unwrap_or(pending.offset);
                    if matched_count > total_count {
                        return Err("Timeline matched count exceeds total run records.".into());
                    }
                    if !snapshot.records.is_empty()
                        && offset + snapshot.records.len() > matched_count
                    {
                        return Err(
                            "Timeline matched total is smaller than the returned record page."
                                .into(),
                        );
                    }
                    for record in &mut snapshot.records {
                        if record.kind == "control_refused" {
                            self.control_pending = None;
                            self.notice = format!("Control refused: {}", record.reason);
                        }
                        if let Some(o) = &mut record.observation {
                            o.screenshot.base64.clear();
                        }
                    }
                    self.total_records = total_count;
                    self.matched_records = matched_count;
                    self.records_offset = offset;
                    self.timeline_paged = true;
                    self.records = std::mem::take(&mut snapshot.records);
                    self.live_timeline.invalidate();
                    if self
                        .selected_record
                        .is_some_and(|idx| idx >= self.records.len())
                    {
                        self.selected_record = None;
                    }
                } else {
                    if pending.cursor != self.records.len() {
                        return Err("Timeline cursor no longer matches local history.".into());
                    }
                    self.total_records = total.unwrap_or(pending.cursor + snapshot.records.len());
                    if self.total_records < pending.cursor + snapshot.records.len() {
                        return Err(
                            "Timeline total is smaller than the returned record range.".into()
                        );
                    }
                    if self.records.len() + snapshot.records.len() > MAX_RECORDS {
                        return Err(
                            "Timeline exceeds 4096 records; results were not silently truncated."
                                .into(),
                        );
                    }
                    for record in &mut snapshot.records {
                        if record.kind == "control_refused" {
                            self.control_pending = None;
                            self.notice = format!("Control refused: {}", record.reason);
                        }
                        if let Some(o) = &mut record.observation {
                            o.screenshot.base64.clear();
                        }
                    }
                    let prev_len = self.records.len();
                    self.records.append(&mut snapshot.records);
                    self.matched_records = self.total_records;
                    self.records_offset = 0;
                    self.live_timeline
                        .append_records(&self.records, prev_len, self.records_offset);
                    if self.total_records > MAX_RECORDS {
                        self.timeline_paged = true;
                    }
                }
                if snapshot.facets.is_some() {
                    self.timeline_facets = snapshot.facets.clone();
                }
                if snapshot.finished {
                    self.control_pending = None;
                }
                if let Some(o) = &mut snapshot.observation {
                    Arc::make_mut(o).screenshot.base64.clear();
                }
                if self
                    .control_pending
                    .as_ref()
                    .is_some_and(|(epoch, sequence, observation)| {
                        snapshot.state.epoch != *epoch
                            || snapshot.state.sequence > *sequence
                            || snapshot.capture_id() != observation
                    })
                {
                    self.control_pending = None;
                }
                if let Some(report) = &snapshot.report {
                    self.evidence
                        .set_loaded(Payload::from_value(report.clone()));
                }
                self.run_assisted = snapshot.assisted;
                if self.control_pending.is_none()
                    && self.notice
                        == "Control submitted; awaiting the coordinator's resulting state."
                {
                    self.notice = format!("Coordinator state: {}", run_status(&snapshot));
                }
                self.run = Some(snapshot);
                self.snapshot_valid = true;
            }
            "jarvis.run.control" => {
                self.notice = match &self.run {
                    Some(run) if self.control_pending.is_none() => {
                        format!("Coordinator state: {}", run_status(run))
                    }
                    _ => "Control submitted; awaiting the coordinator's resulting state.".into(),
                };
                self.next_poll = Instant::now();
            }
            "jarvis.run.assist" => {
                if value.get("admitted") != Some(&Value::Bool(true)) {
                    return Err("Assisted recovery was not admitted.".into());
                }
                self.notice =
                    "Assisted recovery started. You can cancel recovery or cancel the run at any time."
                        .into();
                self.next_poll = Instant::now();
            }
            "jarvis.run.assist.cancel" => {
                if value.get("canceled") != Some(&Value::Bool(true)) {
                    return Err("Assisted recovery cancellation was not admitted.".into());
                }
                self.notice =
                    "Assisted recovery canceled. The run remains paused for manual control.".into();
                self.next_poll = Instant::now();
            }
            "jarvis.frame.get" => {
                #[derive(Deserialize)]
                struct Captured {
                    observation: Observation,
                }
                if pending.run_binding.as_deref() != Some(self.run_id.as_str()) {
                    return Err(
                        "Run selection changed; the old session's frame was discarded.".into(),
                    );
                }
                let mut captured: Captured = decode(value)?;
                if captured.observation.observation_id != pending.subject {
                    return Err("Historical frame identity mismatch.".into());
                }
                if self.selected_observation_id() != Some(pending.subject.as_str()) {
                    return Ok(());
                }
                captured.observation.screenshot.base64.clear();
                self.displayed_observation = Some(Arc::new(captured.observation));
            }
            "jarvis.doctor" => {
                self.doctor.set_loaded(Payload::from_value(value));
                if self.doctor_refresh_needed {
                    self.doctor_refresh_needed = false;
                    if self.ops.contains("jarvis.doctor") && !self.busy("jarvis.doctor") {
                        self.request("jarvis.doctor", json!({}), "");
                    }
                }
            }
            "jarvis.evidence.verify" => {
                if pending.subject != self.run_id {
                    return Err(
                        "Run selection changed; stale evidence result was discarded.".into(),
                    );
                }
                self.evidence.set_loaded(Payload::from_value(value));
            }
            "jarvis.evidence.export" => {
                self.notice = format!(
                    "Evidence export for {}: {}",
                    pending.subject,
                    value
                        .get("path")
                        .and_then(Value::as_str)
                        .ok_or("Export response omitted path")?
                );
            }
            "jarvis.trace.load" => {
                self.trace_journal.set_loaded(Payload::from_value(value));
                self.trace_replay.reset();
                self.trace_selected_step = None;
                self.trace_filter_kind.clear();
                self.trace_filter_query.clear();
            }
            "jarvis.trace.replay" => {
                self.trace_replay.set_loaded(Payload::from_value(value));
                self.trace_selected_step = None;
            }
            "jarvis.codegen" => {
                self.generated = value
                    .get("source")
                    .and_then(Value::as_str)
                    .ok_or("Codegen omitted source")?
                    .into()
            }
            "jarvis.key.set" => {
                if value.get("configured") != Some(&Value::Bool(true)) {
                    return Err("Credential was not configured.".into());
                }
                self.notice = "Credential configured in backend memory.".into();
                if self.ops.contains("jarvis.doctor") {
                    if self.busy("jarvis.doctor") {
                        self.doctor_refresh_needed = true;
                    } else {
                        self.request("jarvis.doctor", json!({}), "");
                    }
                }
            }
            "jarvis.inputs.profiles" => {
                #[derive(Deserialize)]
                struct ProfilesReply {
                    profiles: Vec<InputsProfile>,
                }
                let reply: ProfilesReply = decode(value)?;
                if reply.profiles.len() > 512 {
                    return Err("Inputs profile catalog exceeds 512 entries.".into());
                }
                self.inputs_profiles = reply.profiles;
                let keep = !self.selected_inputs_app.is_empty()
                    && self
                        .inputs_profiles
                        .iter()
                        .any(|p| p.application == self.selected_inputs_app);
                if !keep {
                    self.selected_inputs_app = self
                        .inputs_profiles
                        .first()
                        .map(|p| p.application.clone())
                        .unwrap_or_default();
                    self.stored_input_keys.clear();
                    self.inputs_drafts.clear();
                }
                if !self.selected_inputs_app.is_empty()
                    && self.ops.contains("jarvis.inputs.list-keys")
                    && !self.busy("jarvis.inputs.list-keys")
                {
                    let app = self.selected_inputs_app.clone();
                    self.request("jarvis.inputs.list-keys", json!({"application":app}), &app);
                }
            }
            "jarvis.inputs.list-keys" => {
                #[derive(Deserialize)]
                struct KeysReply {
                    keys: Vec<String>,
                }
                let reply: KeysReply = decode(value)?;
                if pending.subject == self.selected_inputs_app {
                    self.stored_input_keys = reply.keys.into_iter().collect();
                }
            }
            "jarvis.inputs.put" => {
                if value.get("stored") != Some(&Value::Bool(true)) {
                    return Err("Input value was not stored.".into());
                }
                self.notice = format!("Input {} stored.", pending.subject);
                if !self.selected_inputs_app.is_empty()
                    && self.ops.contains("jarvis.inputs.list-keys")
                    && !self.busy("jarvis.inputs.list-keys")
                {
                    let app = self.selected_inputs_app.clone();
                    self.request("jarvis.inputs.list-keys", json!({"application":app}), &app);
                }
            }
            "jarvis.inputs.delete" => {
                let deleted = value.get("deleted") == Some(&Value::Bool(true));
                self.notice = if deleted {
                    format!("Input {} deleted.", pending.subject)
                } else {
                    format!("Input {} was not stored.", pending.subject)
                };
                if !self.selected_inputs_app.is_empty()
                    && self.ops.contains("jarvis.inputs.list-keys")
                    && !self.busy("jarvis.inputs.list-keys")
                {
                    let app = self.selected_inputs_app.clone();
                    self.request("jarvis.inputs.list-keys", json!({"application":app}), &app);
                }
            }
            "jarvis.discovery.start" => {
                self.discovery_id = value
                    .get("run_id")
                    .and_then(Value::as_str)
                    .ok_or("Discovery omitted run_id")?
                    .into();
                self.discovery_records.clear();
                self.discovery.begin_loading("Discovery running…");
                self.discovery_finished = false;
                self.next_poll = Instant::now();
            }
            "jarvis.discovery.get" => {
                let was_finished = self.discovery_finished;
                self.discovery_finished = value.get("finished") == Some(&Value::Bool(true));
                let mut value = value;
                strip_observation_screenshot(&mut value);
                if let Some(obj) = value.as_object_mut() {
                    let had_records = obj.contains_key("records");
                    let mut incoming = obj
                        .get("records")
                        .and_then(Value::as_array)
                        .cloned()
                        .unwrap_or_default();
                    for record in &mut incoming {
                        strip_observation_screenshot(record);
                    }
                    if pending.cursor == 0 {
                        self.discovery_records = incoming;
                    } else if pending.cursor == self.discovery_records.len() {
                        self.discovery_records.extend(incoming);
                    }
                    if had_records || !self.discovery_records.is_empty() {
                        obj.insert(
                            "records".into(),
                            Value::Array(self.discovery_records.clone()),
                        );
                    }
                }
                let payload = Payload::from_value(value);
                if self.discovery_finished {
                    self.discovery.set_loaded(payload);
                } else {
                    self.discovery = AsyncResult::Loading {
                        status: "Discovery in progress…".into(),
                        previous: Some(payload),
                    };
                }
                if self.discovery_finished && !was_finished {
                    self.request("jarvis.catalog.list", json!({}), "");
                }
            }
            "jarvis.job.cancel" => {
                let reply: JobReply = decode(value)?;
                self.jobs.remove(&reply.job_id);
                self.notice = format!("{} {}.", reply.operation, reply.status);
            }
            _ => return Err("Unhandled backend operation response.".into()),
        }
        Ok(())
    }

    fn pending_approval_runs(&self) -> Vec<&RunSummary> {
        self.run_list
            .runs
            .iter()
            .filter(|r| !r.finished && r.state.phase == "awaiting_approval")
            .collect()
    }

    fn pending_approval_count(&self) -> usize {
        let mut count = self.pending_approval_runs().len();
        if let Some(run) = &self.run
            && !run.finished
            && run.state.phase == "awaiting_approval"
            && !self.run_list.runs.iter().any(|r| r.run_id == run.run_id)
        {
            count += 1;
        }
        count
    }

    fn open_approval_drawer(&mut self) {
        self.approval_drawer_open = true;
        let awaiting: Vec<String> = self
            .pending_approval_runs()
            .into_iter()
            .map(|r| r.run_id.clone())
            .collect();
        let target = if awaiting.iter().any(|id| id == &self.run_id) {
            Some(self.run_id.clone())
        } else if let Some(first) = awaiting.first() {
            Some(first.clone())
        } else {
            self.run
                .as_ref()
                .filter(|r| !r.finished && r.state.phase == "awaiting_approval")
                .map(|r| r.run_id.clone())
        };
        if let Some(id) = target {
            // Preserve single-run snapshot ownership: opening the drawer for a
            // run clears stale controls and requires a fresh `jarvis.run.get`.
            self.select_run_in_place(id);
        }
    }

    pub fn draw(&mut self, ui: &mut egui::Ui) {
        self.poll(ui.ctx());
        self.handle_dropped_files(ui.ctx());
        let pending_count = self.pending_approval_count();
        self.session.flush_raw_edit_if_idle(Instant::now());
        if ui.ctx().input(|i| i.viewport().close_requested())
            && !self.allow_close
            && self.session.is_dirty()
        {
            ui.ctx()
                .send_viewport_cmd(egui::ViewportCommand::CancelClose);
            self.pending_transition = Some(PendingTransition::CloseWindow);
        }
        egui::Panel::top("heading").show(ui, |ui| {
            ui.horizontal(|ui| {
                ui.heading("Jarvis");
                ui.label("Native automation workbench");
                ui.separator();
                let status_color = match &self.lifecycle {
                    BackendLifecycle::Connected { .. } => egui::Color32::from_rgb(30, 130, 76),
                    BackendLifecycle::Connecting { .. } => egui::Color32::from_rgb(180, 120, 20),
                    BackendLifecycle::Disconnected { .. } => egui::Color32::from_rgb(186, 26, 26),
                    BackendLifecycle::Unconfigured { .. } => egui::Color32::from_rgb(110, 110, 118),
                };
                let (dot_rect, _) =
                    ui.allocate_exact_size(egui::vec2(8.0, 8.0), egui::Sense::hover());
                ui.painter()
                    .circle_filled(dot_rect.center(), 4.0, status_color);
                ui.colored_label(status_color, self.lifecycle_label());
                ui.separator();
                ui.label(format!(
                    "{} request(s) · {} job(s)",
                    self.pending.len(),
                    self.jobs.len()
                ));
                if matches!(self.lifecycle, BackendLifecycle::Disconnected { .. })
                    && ui.button("Reconnect backend").clicked()
                {
                    self.launch_backend_from_inputs();
                }
                ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                    let (pill_label, pill_fill, pill_stroke, pill_text) = if pending_count > 0 {
                        (
                            format!("Approvals pending ({pending_count})"),
                            egui::Color32::from_rgb(255, 220, 195),
                            egui::Stroke::new(1.0, egui::Color32::from_rgb(255, 183, 125)),
                            egui::Color32::from_rgb(110, 57, 0),
                        )
                    } else {
                        (
                            "Approval queue (0)".into(),
                            egui::Color32::from_rgb(236, 238, 243),
                            egui::Stroke::new(1.0, egui::Color32::from_rgb(195, 198, 215)),
                            egui::Color32::from_rgb(67, 70, 85),
                        )
                    };
                    let pill = egui::Button::new(egui::RichText::new(pill_label).color(pill_text))
                        .fill(pill_fill)
                        .stroke(pill_stroke)
                        .corner_radius(egui::CornerRadius::same(12));
                    if ui.add(pill).clicked() {
                        if self.approval_drawer_open {
                            self.approval_drawer_open = false;
                        } else {
                            self.open_approval_drawer();
                        }
                    }
                });
            });
            ui.separator();
            // Permanent status row for self.notice (never hidden by self.error).
            ui.horizontal_wrapped(|ui| {
                ui.label(&self.notice);
            });
            if let Some(diagnostic) = self
                .doctor
                .value()
                .and_then(|payload| payload.parsed.as_ref())
                .filter(|diag| diag.has_core_failures())
            {
                let failed_labels: Vec<String> = diagnostic
                    .failed_core_checks()
                    .into_iter()
                    .map(|check| {
                        if check.label.is_empty() {
                            check.id.clone()
                        } else {
                            check.label.clone()
                        }
                    })
                    .collect();
                let summary = if failed_labels.is_empty() {
                    "Host readiness checks failed.".to_owned()
                } else {
                    format!(
                        "Host readiness: {} core check(s) failed ({})",
                        failed_labels.len(),
                        failed_labels.join(", ")
                    )
                };
                let mut open_diagnostics = false;
                let mut recheck = false;
                egui::Frame::group(ui.style()).show(ui, |ui| {
                    ui.horizontal_wrapped(|ui| {
                        ui.colored_label(egui::Color32::from_rgb(180, 40, 35), &summary);
                        if ui.button("Open Diagnostics").clicked() {
                            open_diagnostics = true;
                        }
                        if ui
                            .add_enabled(!self.busy("jarvis.doctor"), egui::Button::new("Re-check"))
                            .clicked()
                        {
                            recheck = true;
                        }
                    });
                });
                if open_diagnostics {
                    self.tab = Tab::Diagnostics;
                }
                if recheck {
                    self.request("jarvis.doctor", json!({}), "");
                }
            }
            let can_cancel = self.is_connected() && self.ops.contains("jarvis.job.cancel");
            let mut cancel_job_id = None;
            for (job_id, job) in &self.jobs {
                ui.push_id(job_id, |ui| {
                    ui.horizontal(|ui| {
                        ui.small(format!(
                            "{} · {}",
                            op_label(&job.original.op),
                            job_status_label(&job.status)
                        ));
                        if can_cancel && ui.small_button("Cancel").clicked() {
                            cancel_job_id = Some(job_id.clone());
                        }
                    });
                });
            }
            if let Some(job_id) = cancel_job_id {
                self.cancel_job(&job_id, false);
            }
            // Separate dismissable error alert bar.
            if !self.error.is_empty() {
                ui.add_space(4.0);
                egui::Frame::new()
                    .fill(egui::Color32::from_rgb(255, 218, 214))
                    .stroke(egui::Stroke::new(
                        1.0,
                        egui::Color32::from_rgb(198, 150, 146),
                    ))
                    .corner_radius(egui::CornerRadius::same(4))
                    .inner_margin(egui::Margin::symmetric(8, 6))
                    .show(ui, |ui| {
                        ui.horizontal(|ui| {
                            ui.colored_label(egui::Color32::from_rgb(147, 0, 10), &self.error);
                            ui.with_layout(
                                egui::Layout::right_to_left(egui::Align::Center),
                                |ui| {
                                    if ui.button("Dismiss").clicked() {
                                        self.error.clear();
                                    }
                                    if ui.button("Copy").clicked() {
                                        ui.ctx().copy_text(self.error.clone());
                                    }
                                    if ui.button("Open logs").clicked() {
                                        self.open_logs_drawer(true);
                                    }
                                },
                            );
                        });
                    });
            }
        });
        egui::Panel::left("navigation")
            .resizable(false)
            .default_size(170.0)
            .show(ui, |ui| {
                ui.add_space(16.0);
                let editor_label = if self.session.is_dirty() {
                    "Editor •"
                } else {
                    "Editor"
                };
                for (tab, label) in [
                    (Tab::Catalog, "Catalog"),
                    (Tab::Editor, editor_label),
                    (Tab::Inputs, "Inputs"),
                    (Tab::Run, "Run & takeover"),
                    (Tab::Bindings, "Go bindings"),
                    (Tab::Discovery, "Discovery"),
                    (Tab::Diagnostics, "Diagnostics"),
                    (Tab::Evidence, "Evidence & replay"),
                ] {
                    if tab == Tab::Run && pending_count > 0 {
                        ui.horizontal(|ui| {
                            ui.selectable_value(&mut self.tab, tab, label);
                            egui::Frame::new()
                                .fill(egui::Color32::from_rgb(255, 220, 195))
                                .corner_radius(egui::CornerRadius::same(4))
                                .inner_margin(egui::Margin::symmetric(5, 1))
                                .show(ui, |ui| {
                                    ui.label(
                                        egui::RichText::new(pending_count.to_string())
                                            .small()
                                            .strong()
                                            .color(egui::Color32::from_rgb(110, 57, 0)),
                                    );
                                });
                        });
                    } else {
                        ui.selectable_value(&mut self.tab, tab, label);
                    }
                }
                ui.separator();
                ui.label("Workspace");
                let root_display = if self.root.as_os_str().is_empty() {
                    "Unconfigured".to_owned()
                } else {
                    self.root.display().to_string()
                };
                ui.small(root_display);
                if let Some(run) = &self.run {
                    ui.separator();
                    ui.label(run_status(run));
                    ui.small(&run.run_id);
                }
            });
        self.logs_drawer_ui(ui);
        if self.approval_drawer_open {
            egui::Panel::right("approval-drawer")
                .resizable(true)
                .default_size(340.0)
                .min_size(300.0)
                .max_size(460.0)
                .show(ui, |ui| self.approval_drawer_ui(ui));
        }
        egui::CentralPanel::default().show(ui, |ui| {
            if self.anchor_studio.is_some() {
                self.anchor_studio_ui(ui);
            } else {
                egui::ScrollArea::vertical()
                    .id_salt("page-scroll")
                    .show(ui, |ui| {
                        self.interrupted_run_banner_ui(ui);
                        if matches!(self.lifecycle, BackendLifecycle::Unconfigured { .. })
                            && self.tab != Tab::Diagnostics
                        {
                            self.launch_paths_ui(ui);
                            ui.separator();
                        }
                        match self.tab {
                            Tab::Catalog => self.catalog_ui(ui),
                            Tab::Editor => self.editor_ui(ui),
                            Tab::Inputs => self.inputs_ui(ui),
                            Tab::Run => self.run_ui(ui),
                            Tab::Bindings => self.bindings_ui(ui),
                            Tab::Discovery => self.discovery_ui(ui),
                            Tab::Diagnostics => self.diagnostics_ui(ui),
                            Tab::Evidence => self.evidence_ui(ui),
                        }
                    });
            }
        });
        self.transition_modal_ui(ui.ctx());
        if let Some(delay) = self.next_repaint_delay(Instant::now()) {
            ui.ctx().request_repaint_after(delay);
        }
    }

    fn interrupted_run_banner_ui(&mut self, ui: &mut egui::Ui) {
        let Some(interrupted) = self.interrupted_run.clone() else {
            return;
        };
        let mut clear = false;
        let mut inspect = false;
        egui::Frame::new()
            .fill(egui::Color32::from_rgb(255, 243, 224))
            .stroke(egui::Stroke::new(
                1.0,
                egui::Color32::from_rgb(218, 174, 120),
            ))
            .corner_radius(egui::CornerRadius::same(4))
            .inner_margin(egui::Margin::symmetric(10, 8))
            .show(ui, |ui| {
                ui.horizontal(|ui| {
                    ui.vertical(|ui| {
                        ui.strong(format!("Interrupted run ({})", interrupted.run_id));
                        let dir_text = if interrupted.evidence_dir.is_empty() {
                            "unavailable".to_owned()
                        } else {
                            interrupted.evidence_dir.clone()
                        };
                        ui.label(format!(
                            "Previous in-memory run cannot resume after reconnect. Evidence directory: {dir_text}"
                        ));
                    });
                    ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                        if ui.button("Clear").clicked() {
                            clear = true;
                        }
                        if ui.button("Inspect evidence").clicked() {
                            inspect = true;
                        }
                    });
                });
            });
        ui.add_space(6.0);
        if inspect {
            self.tab = Tab::Evidence;
        }
        if clear {
            self.interrupted_run = None;
        }
    }

    fn launch_paths_ui(&mut self, ui: &mut egui::Ui) {
        ui.group(|ui| {
            ui.heading("Launch & backend paths");
            ui.label(
                "Verify local binary and workspace paths before starting a new backend process.",
            );
            match &self.lifecycle {
                BackendLifecycle::Unconfigured { reason } => {
                    ui.colored_label(
                        egui::Color32::from_rgb(147, 0, 10),
                        format!("Configuration required: {reason}"),
                    );
                }
                BackendLifecycle::Disconnected { reason, exit_code } => {
                    let detail = match exit_code {
                        Some(code) => format!("Disconnected (exit code {code}): {reason}"),
                        None => format!("Disconnected: {reason}"),
                    };
                    ui.colored_label(egui::Color32::from_rgb(147, 0, 10), detail);
                }
                BackendLifecycle::Connecting { .. } => {
                    ui.label("Connecting to backend process…");
                }
                BackendLifecycle::Connected { .. } => {
                    ui.label(format!("Connected (generation {}).", self.generation));
                }
            }
            let dialog_busy = self.active_dialog.is_some();
            if Self::path_input_row(
                ui,
                "Backend binary path",
                "backend-binary-path",
                &mut self.backend_path_input,
                "Browse…",
                dialog_busy,
            ) {
                self.open_dialog(DialogTarget::BackendBinary, ui.ctx());
            }
            if Self::path_input_row(
                ui,
                "Workspace root",
                "workspace-root-path",
                &mut self.root_path_input,
                "Browse…",
                dialog_busy,
            ) {
                self.open_dialog(DialogTarget::WorkspaceRoot, ui.ctx());
            }
            ui.horizontal(|ui| {
                ui.small("Process will launch in local-only mode on stdio.");
                if ui.button("Launch backend").clicked() {
                    self.launch_backend_from_inputs();
                }
            });
        });
    }

    fn logs_drawer_ui(&mut self, ui: &mut egui::Ui) {
        egui::Panel::bottom("backend-logs")
            .resizable(false)
            .show(ui, |ui| {
                ui.horizontal(|ui| {
                    ui.strong("Backend logs");
                    let prev_source = self.log_source;
                    ui.selectable_value(&mut self.log_source, LogSource::Durable, "Durable log");
                    ui.selectable_value(&mut self.log_source, LogSource::Stderr, "Process stderr");
                    if self.log_source == LogSource::Durable
                        && prev_source != LogSource::Durable
                        && self.logs_open
                        && self.durable_logs.is_empty()
                        && !self.durable_log_loading
                    {
                        self.refresh_durable_logs();
                    }
                    ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                        let toggle_label = if self.logs_open { "Collapse" } else { "Expand" };
                        if ui.button(toggle_label).clicked() {
                            if self.logs_open {
                                self.logs_open = false;
                            } else {
                                self.open_logs_drawer(false);
                            }
                        }
                        if self.logs_open
                            && self.log_source == LogSource::Durable
                            && ui
                                .add_enabled(!self.durable_log_loading, egui::Button::new("Refresh"))
                                .clicked()
                        {
                            self.refresh_durable_logs();
                        }
                    });
                });
                if !self.logs_open {
                    return;
                }
                ui.separator();
                match self.log_source {
                    LogSource::Durable => {
                        if self.durable_log_loading {
                            ui.label("Loading durable logs…");
                        }
                        if !self.durable_log_error.is_empty() {
                            ui.colored_label(
                                egui::Color32::from_rgb(147, 0, 10),
                                &self.durable_log_error,
                            );
                        }
                        if !self.durable_log_dir.is_empty() {
                            let status = match self.durable_log_enabled {
                                Some(true) => "enabled",
                                Some(false) => "disabled",
                                None => "unknown",
                            };
                            ui.small(format!(
                                "Directory: {} ({status})",
                                self.durable_log_dir
                            ));
                        }
                        let start = self
                            .durable_logs
                            .len()
                            .saturating_sub(MAX_LOG_DRAWER_LINES);
                        let visible = &self.durable_logs[start..];
                        egui::ScrollArea::vertical()
                            .id_salt("backend-logs-durable-scroll")
                            .max_height(190.0)
                            .show(ui, |ui| {
                                if visible.is_empty() && !self.durable_log_loading {
                                    ui.small("No durable log entries loaded.");
                                }
                                for line in visible {
                                    if line.contains("ERROR") || line.contains("FATAL") {
                                        ui.colored_label(
                                            egui::Color32::from_rgb(147, 0, 10),
                                            egui::RichText::new(line).monospace(),
                                        );
                                    } else {
                                        ui.monospace(line);
                                    }
                                }
                            });
                    }
                    LogSource::Stderr => {
                        let (lines, truncated) = self.stderr.snapshot();
                        if truncated {
                            ui.small(
                                "Showing newest redacted stderr lines (in-memory 16 KiB ring buffer).",
                            );
                        }
                        let start = lines.len().saturating_sub(MAX_LOG_DRAWER_LINES);
                        let visible = &lines[start..];
                        egui::ScrollArea::vertical()
                            .id_salt("backend-logs-stderr-scroll")
                            .max_height(190.0)
                            .show(ui, |ui| {
                                if visible.is_empty() {
                                    ui.small("No backend stderr output captured for this process.");
                                }
                                for line in visible {
                                    if line.contains("FATAL")
                                        || line.contains("ERROR")
                                        || line.contains("panic")
                                    {
                                        ui.colored_label(
                                            egui::Color32::from_rgb(147, 0, 10),
                                            egui::RichText::new(line).monospace(),
                                        );
                                    } else {
                                        ui.monospace(line);
                                    }
                                }
                            });
                    }
                }
            });
    }

    fn request_transition(&mut self, transition: PendingTransition, ctx: &egui::Context) {
        if self.session.is_dirty() {
            self.pending_transition = Some(transition);
        } else {
            self.execute_transition(transition, ctx);
        }
    }

    fn execute_transition(&mut self, transition: PendingTransition, ctx: &egui::Context) {
        match transition {
            PendingTransition::OpenCatalogEntry(entry, target_tab) => {
                self.selected_id = entry.id.clone();
                self.capability_path = entry.path.clone();
                self.request(
                    "jarvis.capability.read",
                    json!({"path":entry.path}),
                    &entry.path,
                );
                self.request("jarvis.catalog.history", json!({"id":entry.id}), &entry.id);
                if target_tab == Tab::Run && !self.has_active_run() {
                    self.launcher_force_open = Some(true);
                }
                self.tab = target_tab;
            }
            PendingTransition::LoadExample { subaccount } => {
                self.execute_load_example(subaccount);
            }
            PendingTransition::LoadCapabilityPath(path) => {
                self.capability_path = path.clone();
                self.request("jarvis.capability.read", json!({"path":path}), &path);
            }
            PendingTransition::ReviewDiscoveredEntry(entry) => {
                self.capability_path = entry.path.clone();
                self.request(
                    "jarvis.capability.read",
                    json!({"path":entry.path}),
                    &entry.path,
                );
                self.tab = Tab::Editor;
            }
            PendingTransition::CloseWindow => {
                self.allow_close = true;
                ctx.send_viewport_cmd(egui::ViewportCommand::Close);
            }
        }
    }

    fn transition_modal_ui(&mut self, ctx: &egui::Context) {
        let Some(description) = self
            .pending_transition
            .as_ref()
            .map(PendingTransition::description)
        else {
            return;
        };
        let mut cancel = false;
        let mut discard = false;
        egui::Window::new("Unsaved changes")
            .collapsible(false)
            .resizable(false)
            .anchor(egui::Align2::CENTER_CENTER, egui::Vec2::ZERO)
            .show(ctx, |ui| {
                ui.label(format!(
                    "You have unsaved capability edits. Discard them to {description}?"
                ));
                ui.horizontal(|ui| {
                    if ui.button("Cancel").clicked() {
                        cancel = true;
                    }
                    if ui.button("Discard changes").clicked() {
                        discard = true;
                    }
                });
            });
        if cancel {
            self.pending_transition = None;
            self.allow_close = false;
        } else if discard && let Some(transition) = self.pending_transition.take() {
            self.execute_transition(transition, ctx);
        }
    }

    fn perform_undo(&mut self) {
        if self.session.undo() {
            self.after_history_navigation();
        }
    }

    fn perform_redo(&mut self) {
        if self.session.redo() {
            self.after_history_navigation();
        }
    }

    fn perform_revert(&mut self) {
        if self.session.revert_to_baseline() {
            self.after_history_navigation();
        }
    }

    fn after_history_navigation(&mut self) {
        self.compiler_error.clear();
        if self.session.is_dirty() {
            self.notice = "Capability source changed. Compile before invoking or promoting.".into();
        } else if self.current_compilation() {
            self.notice = format!("Compiled revision · {}", self.digest);
        } else {
            self.notice = "Restored baseline capability source.".into();
        }
    }

    fn handle_editor_shortcuts(&mut self, ctx: &egui::Context) {
        if self.pending_transition.is_some() {
            return;
        }
        let open_shortcuts = [
            egui::KeyboardShortcut::new(egui::Modifiers::COMMAND, egui::Key::O),
            egui::KeyboardShortcut::new(egui::Modifiers::CTRL, egui::Key::O),
            egui::KeyboardShortcut::new(egui::Modifiers::MAC_CMD, egui::Key::O),
        ];
        let open = ctx.input_mut(|input| {
            open_shortcuts
                .iter()
                .any(|shortcut| input.consume_shortcut(shortcut))
        });
        if open {
            self.open_dialog(DialogTarget::CapabilityPath, ctx);
            return;
        }
        let redo_shortcuts = [
            egui::KeyboardShortcut::new(
                egui::Modifiers::COMMAND | egui::Modifiers::SHIFT,
                egui::Key::Z,
            ),
            egui::KeyboardShortcut::new(
                egui::Modifiers::CTRL | egui::Modifiers::SHIFT,
                egui::Key::Z,
            ),
            egui::KeyboardShortcut::new(
                egui::Modifiers::MAC_CMD | egui::Modifiers::SHIFT,
                egui::Key::Z,
            ),
            egui::KeyboardShortcut::new(egui::Modifiers::CTRL, egui::Key::Y),
        ];
        let undo_shortcuts = [
            egui::KeyboardShortcut::new(egui::Modifiers::COMMAND, egui::Key::Z),
            egui::KeyboardShortcut::new(egui::Modifiers::CTRL, egui::Key::Z),
            egui::KeyboardShortcut::new(egui::Modifiers::MAC_CMD, egui::Key::Z),
        ];
        let redo = ctx.input_mut(|input| {
            redo_shortcuts
                .iter()
                .any(|shortcut| input.consume_shortcut(shortcut))
        });
        if redo {
            self.perform_redo();
            return;
        }
        let undo = ctx.input_mut(|input| {
            undo_shortcuts
                .iter()
                .any(|shortcut| input.consume_shortcut(shortcut))
        });
        if undo {
            self.perform_undo();
        }
    }

    fn catalog_ui(&mut self, ui: &mut egui::Ui) {
        ui.heading("Capability catalog");
        ui.horizontal_wrapped(|ui| {
            if self.action_button(
                ui,
                "Refresh catalog",
                "Refreshing catalog…",
                "jarvis.catalog.list",
                true,
            ) {
                self.request("jarvis.catalog.list", json!({}), "");
            }
            if self.action_button(
                ui,
                "Load balance example",
                "Loading capability…",
                "jarvis.capability.read",
                true,
            ) {
                self.load_example(false, ui.ctx());
            }
            if self.action_button(
                ui,
                "Load subaccount example",
                "Loading capability…",
                "jarvis.capability.read",
                true,
            ) {
                self.load_example(true, ui.ctx());
            }
        });
        let can_open = self.is_connected()
            && !self.busy("jarvis.catalog.history")
            && self.pending.len() < MAX_PENDING;
        ui.separator();
        let mut clicked_entry: Option<Entry> = None;
        let mut route_action: Option<(Entry, Tab)> = None;
        let selected_entry = self.selected_catalog.as_ref().and_then(|(id, rev)| {
            self.entries
                .iter()
                .find(|entry| entry.id == *id && entry.revision == *rev)
                .cloned()
        });
        ui.columns(2, |columns| {
            let master = &mut columns[0];
            master.heading("Registered capabilities");
            if self.entries.is_empty() {
                master.label("No registered capabilities yet. Load a capability path in the editor or register a compiled revision.");
            }
            for entry in &self.entries {
                let is_selected = self
                    .selected_catalog
                    .as_ref()
                    .is_some_and(|(id, rev)| id == &entry.id && rev == &entry.revision);
                master.group(|ui| {
                    ui.horizontal_wrapped(|ui| {
                        if ui
                            .add_enabled(
                                can_open,
                                egui::Button::selectable(
                                    is_selected,
                                    format!("{} / {}", entry.id, entry.revision),
                                ),
                            )
                            .clicked()
                        {
                            clicked_entry = Some(entry.clone());
                        }
                        if entry.promoted {
                            ui.label("Promoted");
                        }
                    });
                    if !entry.description.is_empty() {
                        ui.label(&entry.description);
                    }
                    ui.small(&entry.sha256);
                });
            }

            let detail = &mut columns[1];
            if let Some(entry) = &selected_entry {
                detail.heading(format!("{} / {}", entry.id, entry.revision));
                if entry.promoted {
                    detail.label("Status: Promoted");
                }
                if !entry.description.is_empty() {
                    detail.label(&entry.description);
                }
                detail.small(format!("Path: {}", entry.path));
                detail.small(format!("SHA-256: {}", entry.sha256));
                detail.add_space(4.0);
                detail.horizontal_wrapped(|ui| {
                    if ui.button("Edit capability").clicked() {
                        route_action = Some((entry.clone(), Tab::Editor));
                    }
                    if ui.button("Launch run").clicked() {
                        route_action = Some((entry.clone(), Tab::Run));
                    }
                    if ui.button("Go bindings").clicked() {
                        route_action = Some((entry.clone(), Tab::Bindings));
                    }
                });
                detail.separator();
                detail.heading("Promotion history");
                async_status_ui(detail, &self.history);
                promotion_history_ui(detail, self.history.value());
            } else {
                detail.heading("Promotion history");
                if self.history.value().is_some() {
                    async_status_ui(detail, &self.history);
                    promotion_history_ui(detail, self.history.value());
                } else {
                    detail.label("Select a capability from the catalog to inspect its promotion history and actions.");
                }
            }
        });
        if let Some(entry) = clicked_entry {
            if self.selected_id != entry.id {
                self.history.reset();
            }
            self.selected_id = entry.id.clone();
            self.selected_catalog = Some((entry.id.clone(), entry.revision.clone()));
            self.request("jarvis.catalog.history", json!({"id":entry.id}), &entry.id);
        }
        if let Some((entry, target_tab)) = route_action {
            self.request_transition(
                PendingTransition::OpenCatalogEntry(entry, target_tab),
                ui.ctx(),
            );
        }
    }

    fn editor_ui(&mut self, ui: &mut egui::Ui) {
        self.handle_editor_shortcuts(ui.ctx());
        ui.horizontal(|ui| {
            ui.heading("Capability editor");
            if self.session.is_dirty() {
                ui.colored_label(egui::Color32::from_rgb(200, 120, 20), "Unsaved changes");
            }
        });
        ui.horizontal(|ui| {
            if ui
                .add_enabled(self.session.can_undo(), egui::Button::new("Undo"))
                .clicked()
            {
                self.perform_undo();
            }
            if ui
                .add_enabled(self.session.can_redo(), egui::Button::new("Redo"))
                .clicked()
            {
                self.perform_redo();
            }
            if ui
                .add_enabled(
                    self.session.is_dirty(),
                    egui::Button::new("Revert to baseline"),
                )
                .clicked()
            {
                self.perform_revert();
            }
        });
        if Self::path_input_row(
            ui,
            "Capability path",
            "capability-path",
            &mut self.capability_path,
            "Browse…",
            self.active_dialog.is_some(),
        ) {
            self.open_dialog(DialogTarget::CapabilityPath, ui.ctx());
        }
        if self.action_button(
            ui,
            "Load capability",
            "Loading capability…",
            "jarvis.capability.read",
            true,
        ) {
            let path = self.capability_path.clone();
            self.request_transition(PendingTransition::LoadCapabilityPath(path), ui.ctx());
        }
        ui.add_space(4.0);
        ui.horizontal(|ui| {
            ui.selectable_value(&mut self.editor_mode, EditorMode::Structured, "Structured");
            ui.selectable_value(&mut self.editor_mode, EditorMode::RawJson, "Raw JSON");
        });
        let now = Instant::now();
        self.session.flush_raw_edit_if_idle(now);
        if !self.session.editor_error.is_empty() {
            ui.colored_label(egui::Color32::RED, &self.session.editor_error);
        }
        if self.session.forms_stale {
            ui.colored_label(
                egui::Color32::from_rgb(200, 120, 20),
                "Structured forms are out of sync with raw JSON. Fix the JSON syntax error or undo to resume form editing.",
            );
        }
        let mut open_anchor_studio = None;
        match self.editor_mode {
            EditorMode::Structured => {
                if self.session.forms_stale {
                    if let Some(document) = &mut self.session.editor {
                        egui::CollapsingHeader::new(
                            "Structured capability editor (last valid state)",
                        )
                        .default_open(false)
                        .show(ui, |ui| {
                            ui.add_enabled_ui(false, |ui| {
                                let _ = document.ui(ui, &mut None);
                            });
                        });
                    }
                } else if self.session.editor.is_some() {
                    let mut form_result: Option<Result<String, String>> = None;
                    if let Some(document) = &mut self.session.editor
                        && document.ui(ui, &mut open_anchor_studio)
                    {
                        form_result = Some(document.source());
                    }
                    if let Some(result) = form_result {
                        self.notice =
                            "Capability source changed. Compile before invoking or promoting."
                                .into();
                        match result {
                            Ok(next_source) => {
                                let prev_source = self.session.source.clone();
                                let prev_error = self.session.editor_error.clone();
                                let prev_stale = self.session.forms_stale;
                                self.session.record_form_edit(
                                    prev_source,
                                    prev_error,
                                    prev_stale,
                                    next_source,
                                );
                                self.compiler_error.clear();
                            }
                            Err(error) => {
                                self.session.editor_error = error;
                            }
                        }
                    }
                } else {
                    ui.label("Load or compile a capability to open its structured forms. Valid raw JSON edits sync forms automatically, while backend compilation remains required before invocation or promotion.");
                }
            }
            EditorMode::RawJson => {
                let label = ui.label("Capability JSON");
                let prev_source =
                    (!self.session.has_pending_raw_edit()).then(|| self.session.source.clone());
                let changed = ui
                    .add(
                        egui::TextEdit::multiline(&mut self.session.source)
                            .id_salt("capability-json")
                            .code_editor()
                            .desired_rows(16)
                            .desired_width(f32::INFINITY)
                            .char_limit(1024 * 1024),
                    )
                    .labelled_by(label.id)
                    .changed();
                if changed {
                    self.compiler_error.clear();
                    self.session.apply_raw_json_edit_at(prev_source, now);
                    self.notice =
                        "Capability source changed. Compile before invoking or promoting.".into();
                }
            }
        }
        if let Some(key) = open_anchor_studio
            && let Some(anchor) = self
                .session
                .editor
                .as_ref()
                .and_then(|document| document.visual_anchor(&key))
                .cloned()
        {
            self.anchor_studio = Some(AnchorStudio::edit_existing(key, &anchor));
        }
        let promote_gate =
            gates::promote_revision(self.current_compilation(), self.capability_path.is_empty());
        ui.horizontal_wrapped(|ui| {
            if self.action_button(
                ui,
                "Compile",
                "Compiling…",
                "jarvis.capability.compile",
                true,
            ) {
                self.request(
                    "jarvis.capability.compile",
                    json!({"source":self.session.source,"register":false}),
                    "",
                );
            }
            if self.action_button(
                ui,
                "Compile & register revision",
                "Compiling & registering…",
                "jarvis.capability.compile",
                true,
            ) {
                self.request(
                    "jarvis.capability.compile",
                    json!({"source":self.session.source,"register":true}),
                    "",
                );
            }
            if self.gated_action_button(
                ui,
                "Promote revision",
                "Promoting revision…",
                "jarvis.catalog.promote",
                &promote_gate,
            ) && let Some(capability) = &self.capability
            {
                let params = json!({"id":capability.id,"revision":capability.revision});
                self.request("jarvis.catalog.promote", params, "");
            }
        });
        gates::gate_hint(ui, Some("Promote revision"), &promote_gate);
        if !self.compiler_error.is_empty() {
            ui.colored_label(egui::Color32::RED, &self.compiler_error);
        }
        if self.current_compilation() {
            ui.small(format!("Compiled SHA-256: {}", self.digest));
        } else {
            ui.label("Compile the current source before invoking or promoting it.");
        }
        egui::CollapsingHeader::new("Revision comparison").show(ui, |ui| {
            ui.label("Equal-position line comparison against the last loaded immutable revision.");
            for line in revision_diff(&self.session.baseline, &self.session.source) {
                ui.monospace(line);
            }
        });
    }

    fn bindings_ui(&mut self, ui: &mut egui::Ui) {
        ui.heading("Go bindings");
        if let Some(capability) = &self.capability {
            ui.label(format!(
                "Active capability: {} / {}",
                capability.id, capability.revision
            ));
            if !self.capability_path.is_empty() {
                ui.small(format!("Path: {}", self.capability_path));
            }
        } else {
            ui.label("No capability loaded.");
        }
        let ready = self.current_compilation() && !self.capability_path.is_empty();
        if ready {
            ui.small(format!("Compiled SHA-256: {}", self.digest));
            ui.label("Compiled revision is ready for Go binding generation.");
        } else {
            ui.group(|ui| {
                let message = if self.capability.is_none() {
                    "No compiled capability is loaded. Load and compile a capability in the Editor before generating a Go binding."
                } else if !self.current_compilation() {
                    "The loaded capability has uncompiled changes. Compile it in the Editor before generating a Go binding."
                } else {
                    "Register or load a capability from a file path in the Editor before generating a Go binding."
                };
                ui.label(message);
                if ui.button("Go to Editor").clicked() {
                    self.tab = Tab::Editor;
                }
            });
        }
        ui.separator();
        editable_text(
            ui,
            "Go package",
            "go-package",
            &mut self.package_name,
            96,
            false,
        );
        let codegen_gate =
            gates::generate_go_binding(self.current_compilation(), self.capability_path.is_empty());
        let generate = self.gated_action_button(
            ui,
            "Generate Go binding",
            "Generating Go binding…",
            "jarvis.codegen",
            &codegen_gate,
        );
        gates::gate_hint(ui, None, &codegen_gate);
        if generate {
            self.request(
                "jarvis.codegen",
                json!({"capability_path":self.capability_path,"package_name":self.package_name}),
                "",
            );
        }
        if !self.generated.is_empty() {
            if ui.button("Copy generated source").clicked() {
                ui.ctx().copy_text(self.generated.clone());
            }
            egui::CollapsingHeader::new("Generated source")
                .default_open(true)
                .show(ui, |ui| {
                    ui.monospace(&self.generated);
                });
        }
    }

    fn load_example(&mut self, subaccount: bool, ctx: &egui::Context) {
        self.request_transition(PendingTransition::LoadExample { subaccount }, ctx);
    }

    fn execute_load_example(&mut self, subaccount: bool) {
        let path = if subaccount {
            "examples/create-subaccount.json"
        } else {
            "examples/balance.json"
        };
        self.capability_path = path.into();
        self.contract_path = if subaccount {
            "scenarios/subaccount.contract.json"
        } else {
            "scenarios/balance-m1001.contract.json"
        }
        .into();
        self.inputs = vec![Input {
            parameter: crate::model::Parameter {
                name: "member_id".into(),
                kind: "string".into(),
                sensitive: true,
            },
            text: "M-1001".into(),
            currency: "USD".into(),
            boolean: false,
        }];
        if subaccount {
            self.inputs.push(Input {
                parameter: crate::model::Parameter {
                    name: "subaccount_name".into(),
                    kind: "string".into(),
                    sensitive: false,
                },
                text: "Travel".into(),
                currency: "USD".into(),
                boolean: false,
            });
        }
        self.request("jarvis.capability.read", json!({"path":path}), path);
        self.tab = Tab::Editor;
    }

    fn current_compilation(&self) -> bool {
        self.capability.is_some()
            && self.session.editor_error.is_empty()
            && !self.session.forms_stale
            && !self.digest.is_empty()
            && self.session.source == self.compiled_source
            && self.capability_path == self.compiled_path
    }

    fn target_inputs_ui(&mut self, ui: &mut egui::Ui) {
        ui.horizontal(|ui| {
            ui.label("Tenant");
            ui.selectable_value(&mut self.tenant, "north".into(), "North");
            ui.selectable_value(&mut self.tenant, "south".into(), "South");
        });
        editable_text(
            ui,
            "Target PID (blank launches the demo)",
            "target-pid",
            &mut self.pid,
            10,
            false,
        );
    }

    fn parameters_ui(&mut self, ui: &mut egui::Ui) {
        for input in &mut self.inputs {
            ui.push_id(&input.parameter.name, |ui| {
                ui.small(format!(
                    "{} · {}{}",
                    input.parameter.name,
                    input.parameter.kind,
                    if input.parameter.sensitive {
                        " · sensitive"
                    } else {
                        ""
                    }
                ));
                if input.parameter.kind == "boolean" {
                    ui.checkbox(&mut input.boolean, &input.parameter.name);
                } else {
                    editable_text(
                        ui,
                        &input.parameter.name,
                        "input-value",
                        &mut input.text,
                        65536,
                        input.parameter.sensitive,
                    );
                }
                if input.parameter.kind == "money" {
                    ui.label("Amount is an integer in minor units (cents for USD).");
                    editable_text(ui, "Currency", "currency", &mut input.currency, 3, false);
                }
            });
        }
    }

    fn invocation(&self) -> Result<Value, String> {
        let mut inputs = BTreeMap::new();
        for input in &self.inputs {
            inputs.insert(input.parameter.name.clone(), input.value()?);
        }
        let mut params = json!({"tenant":self.tenant,"inputs":inputs});
        if !self.pid.is_empty() {
            let pid = self
                .pid
                .parse::<u32>()
                .map_err(|_| "Target PID must be a positive integer")?;
            if pid == 0 {
                return Err("Target PID must be positive".into());
            }
            params["pid"] = json!(pid);
        }
        Ok(params)
    }

    fn start_run(&mut self) {
        match self.invocation() {
            Ok(mut params) => {
                params["capability_path"] = json!(self.capability_path);
                params["contract_path"] = json!(self.contract_path);
                params["assisted"] = json!(self.assisted);
                if self.request("jarvis.run.start", params, "") {
                    self.run_assisted = self.assisted;
                }
            }
            Err(error) => self.error = error,
        }
    }

    fn submit_control(&mut self, control: Result<Control, String>) {
        match control {
            Ok(control) => {
                let binding = self
                    .run
                    .as_ref()
                    .map(|r| (r.state.epoch, r.state.sequence, r.capture_id().into()));
                if self.request(
                    "jarvis.run.control",
                    json!({"run_id":self.run_id,"control":control}),
                    &self.run_id.clone(),
                ) {
                    self.control_pending = binding;
                }
            }
            Err(error) => self.error = error,
        }
    }

    fn has_active_run(&self) -> bool {
        (!self.run_id.is_empty() && self.run.is_none())
            || self.run.as_ref().is_some_and(|r| !r.finished)
    }

    fn new_run_launcher_ui(&mut self, ui: &mut egui::Ui) {
        let active_run = self.has_active_run();
        let id = ui.make_persistent_id("new-run-launcher");
        let mut state = egui::collapsing_header::CollapsingState::load_with_default_open(
            ui.ctx(),
            id,
            !active_run,
        );
        if let Some(open) = self.launcher_force_open.take() {
            state.set_open(open);
        } else if active_run != self.last_active_run {
            state.set_open(!active_run);
        }
        self.last_active_run = active_run;
        state
            .show_header(ui, |ui| {
                ui.strong("New run");
            })
            .body(|ui| {
                if self.current_compilation() && !self.capability_path.is_empty() {
                    if let Some(capability) = &self.capability {
                        ui.label(format!(
                            "Capability: {} / {} ({})",
                            capability.id, capability.revision, self.capability_path
                        ));
                    }
                    ui.small(format!("Compiled SHA-256: {}", self.digest));
                } else {
                    ui.group(|ui| {
                        let message = if self.capability.is_none() {
                            "No compiled capability is loaded. Load and compile a capability in the Editor before starting a native run."
                        } else if !self.current_compilation() {
                            "The loaded capability has uncompiled changes. Compile it in the Editor before starting a native run."
                        } else {
                            "Register or load a capability from a file path in the Editor before starting a native run."
                        };
                        ui.label(message);
                        if ui.button("Go to Editor").clicked() {
                            self.tab = Tab::Editor;
                        }
                    });
                }
                self.target_inputs_ui(ui);
                if Self::path_input_row(
                    ui,
                    "Acceptance contract path",
                    "contract-path",
                    &mut self.contract_path,
                    "Browse…",
                    self.active_dialog.is_some(),
                ) {
                    self.open_dialog(DialogTarget::ContractPath, ui.ctx());
                }
                self.parameters_ui(ui);
                ui.checkbox(
                    &mut self.assisted,
                    "Allow assisted recovery for this invocation",
                );
                ui.label(
                    "Assisted recovery is requested explicitly while paused and leaves resumption to you.",
                );
                let start_run_gate = gates::start_native_run(StartRunGateInput {
                    current_compilation: self.current_compilation(),
                    capability_path_empty: self.capability_path.is_empty(),
                    contract_path_empty: self.contract_path.is_empty(),
                    desktop_owner_active: !self.run_list.desktop_owner.is_empty(),
                    run_start_busy: self.busy("jarvis.run.start"),
                    discovery_finished: self.discovery_finished,
                    active_run_unfinished: self.run.as_ref().is_some_and(|r| !r.finished),
                });
                let start = self.gated_action_button(
                    ui,
                    "Start native run",
                    "Starting native run…",
                    "jarvis.run.start",
                    &start_run_gate,
                );
                gates::gate_hint(ui, None, &start_run_gate);
                if start {
                    self.start_run();
                }
            });
    }

    fn run_ui(&mut self, ui: &mut egui::Ui) {
        ui.heading("Session & execution");
        self.new_run_launcher_ui(ui);
        ui.separator();
        self.sessions_ui(ui);
        if self.run.is_none() {
            ui.label(if self.run_id.is_empty() {
                "Configure parameters in New run above and click Start native run to create a native session."
            } else {
                "Waiting for the first run snapshot…"
            });
            return;
        }
        let mut control = None;
        let mut frame_id = None;
        let mut return_to_latest = false;
        let mut human = false;
        let mut assist = false;
        let mut cancel_assist = false;
        let assist_busy = self.busy("jarvis.run.assist");
        let cancel_assist_busy = self.busy("jarvis.run.assist.cancel");
        let connected = self.is_connected();
        {
            let run = self.run.as_ref().expect("run checked above");
            ui.label(format!("{} · {}", run.run_id, run_status(run)));
            ui.monospace(format!(
                "Session {} · epoch {} · event {} · step {}",
                run.state.session_id, run.state.epoch, run.state.sequence, run.state.step_index
            ));
            ui.small(format!("Capability {}", run.state.capability_sha256));
            if !run.error.is_empty() {
                ui.colored_label(egui::Color32::RED, &run.error);
            }
            if !run.state.reason.is_empty() {
                ui.label(&run.state.reason);
            }
            if !run.assistance.is_empty() {
                ui.label(format!("Assisted recovery: {}", run.assistance));
            }
            if let Some(reconciliation) = &run.reconciliation {
                ui.heading("Observation after uncertain delivery");
                ui.label("The action outcome remains unknown and acceptance remains incomplete. A later UI observation does not prove durable application state. This run cannot resume or repeat the action.");
                reconciliation_ui(ui, reconciliation);
                if reconciliation.status == "observed"
                    && ui.button("Show reconciliation capture").clicked()
                {
                    self.selected_record = self.records.iter().position(|r| {
                        r.observation
                            .as_ref()
                            .is_some_and(|o| o.observation_id == reconciliation.observation_id)
                    });
                    frame_id = Some(reconciliation.observation_id.clone());
                }
            }
            let idle = self.is_connected()
                && self.snapshot_valid
                && !self.busy("jarvis.run.control")
                && self.control_pending.is_none();
            ui.horizontal(|ui| {
                for (kind, label) in [
                    ("pause", "Pause / take over"),
                    ("resume", "Resume automation"),
                    ("cancel", "Cancel run"),
                ] {
                    if ui
                        .add_enabled(idle && run.control(kind).is_ok(), egui::Button::new(label))
                        .clicked()
                    {
                        control = Some(run.control(kind));
                    }
                }
            });
            if run.state.phase == "awaiting_approval" {
                if self.approval_drawer_open {
                    ui.group(|ui| {
                        ui.horizontal(|ui| {
                            ui.label("Approval queue is open in the right-hand drawer.");
                            if ui.button("Close approval drawer").clicked() {
                                self.approval_drawer_open = false;
                            }
                        });
                    });
                } else {
                    let (card_control, card_return_to_latest) =
                        self.approval_card_ui(ui, run, idle, "run-tab");
                    if card_control.is_some() {
                        control = card_control;
                    }
                    return_to_latest |= card_return_to_latest;
                }
            }
            if run.state.phase == "paused" {
                let control_in_flight =
                    self.busy("jarvis.run.control") || self.control_pending.is_some();
                ui.group(|ui| {
                    ui.heading("Human control of this session");
                    ui.label("Each press sends one broker action, bound to this session and fresh observation.");
                    let readiness = &run.assistance_readiness;
                    ui.label("Assisted recovery can only press one unique enabled Back or Dismiss button from a fresh paused capture in the current epoch.");
                    if !readiness.eligible_targets.is_empty() {
                        ui.label(format!(
                            "Eligible recovery targets: {}",
                            readiness.eligible_targets.join(", ")
                        ));
                    }
                    for reason in &readiness.blocking_reasons {
                        ui.colored_label(
                            egui::Color32::from_rgb(180, 110, 0),
                            format!("Recovery blocked: {reason}"),
                        );
                    }
                    let assist_gate = gates::assisted_recovery(AssistedRecoveryGateInput {
                        ready: connected,
                        snapshot_valid: self.snapshot_valid,
                        run_assisted: self.run_assisted,
                        assistance_status: &run.assistance,
                        assist_busy,
                        control_in_flight,
                    });
                    ui.horizontal(|ui| {
                        let can_assist = idle
                            && assist_gate.enabled()
                            && readiness.eligible
                            && !readiness.running;
                        let response = ui
                            .add_enabled(can_assist, egui::Button::new("Request one assisted recovery"));
                        if response.clicked() {
                            assist = true;
                        }
                        if !assist_gate.enabled() {
                            response.on_disabled_hover_text(assist_gate.tooltip_text());
                        }
                        if readiness.running {
                            let can_cancel_assist =
                                connected && self.snapshot_valid && !cancel_assist_busy;
                            if ui
                                .add_enabled(can_cancel_assist, egui::Button::new("Cancel recovery"))
                                .clicked()
                            {
                                cancel_assist = true;
                            }
                        }
                    });
                    gates::gate_hint(ui, None, &assist_gate);
                    ui.label("After assisted recovery, inspect the new capture and resume manually.");
                    ui.horizontal(|ui| {
                        for (kind,label) in [("focus","Focus attached window"),("refresh","Capture current state")] {
                            if ui.add_enabled(idle, egui::Button::new(label)).clicked() { control = Some(run.control(kind)); }
                        }
                    });
                    let observation = run.observation.as_ref().filter(|o| o.complete && o.epoch == run.state.epoch);
                    if let Some(observation) = observation {
                        ui.label(format!("{} · PID {} · window {}", observation.window.title, observation.window.pid, observation.window.window_id));
                        ui.horizontal(|ui| {
                            ui.selectable_value(&mut self.human_kind, "press".into(), "Press control");
                            ui.selectable_value(&mut self.human_kind, "set_value".into(), "Set value");
                        });
                        let compatible_nodes =
                            gates::compatible_human_nodes(&observation.nodes, &self.human_kind);
                        if !self.selected_node.is_empty()
                            && !compatible_nodes
                                .iter()
                                .any(|node| node.id == self.selected_node)
                        {
                            self.selected_node.clear();
                        }
                        let selected_label = compatible_nodes
                            .iter()
                            .find(|node| node.id == self.selected_node)
                            .map(|node| gates::format_takeover_node_label(node))
                            .unwrap_or_else(|| {
                                if compatible_nodes.is_empty() {
                                    "No compatible controls for this action".into()
                                } else {
                                    "Choose a compatible control".into()
                                }
                            });
                        egui::ComboBox::from_label("Human action target")
                            .selected_text(selected_label)
                            .show_ui(ui, |ui| {
                                if compatible_nodes.is_empty() {
                                    ui.weak("No compatible controls available for this action.");
                                } else {
                                    for node in &compatible_nodes {
                                        ui.selectable_value(
                                            &mut self.selected_node,
                                            node.id.clone(),
                                            gates::format_takeover_node_label(node),
                                        );
                                    }
                                }
                            });
                        if self.human_kind == "set_value" {
                            editable_text(ui, "Human replacement text", "human-text", &mut self.human_text, 65536, false);
                        }
                        let has_compatible_selection = compatible_nodes
                            .iter()
                            .any(|node| node.id == self.selected_node);
                        let human_gate = gates::human_action(HumanActionGateInput {
                            ready: connected,
                            snapshot_valid: self.snapshot_valid,
                            control_in_flight,
                            action_kind: &self.human_kind,
                            compatible_count: compatible_nodes.len(),
                            has_compatible_selection,
                        });
                        if gates::gated_button_in_row(ui, "Apply this human action", &human_gate, idle).clicked() {
                            human = true;
                        }
                        gates::gate_hint(ui, None, &human_gate);
                    } else { ui.label("Capture a fresh state in this epoch before choosing a target."); }
                });
            }
            if let Some(outputs) = &run.state.outputs {
                egui::CollapsingHeader::new("Typed outputs").show(ui, |ui| {
                    typed_outputs_ui(ui, outputs);
                });
            }
            if let Some(matching) = &run.matching {
                egui::CollapsingHeader::new("Selector candidates / refusal inspector").default_open(true).show(ui, |ui| {
                    if matching.selector.get("visual").is_some() {
                        ui.label("Visual locator: exhaustive exact native matching is required. Semantic candidate scores cannot authorize this target.");
                        let mut selector = matching.selector.clone();
                        if let Some(visual) = selector.get_mut("visual").and_then(Value::as_object_mut) { visual.remove("png_base64"); }
                        selector_summary_ui(ui, &selector, "visual-selector-json");
                        if let Some(visual) = &run.state.observation.visual {
                            ui.label("One native match is bound to this observation.");
                            visual_match_summary_ui(ui, visual);
                        } else { ui.label("No bound native visual match is available; inspect the recorded refusal."); }
                        return;
                    }
                    ui.label(format!("{} · {} exact matches · {} of {} candidates shown{}", matching.confidence, matching.exact_matches, matching.candidates.len(), matching.total_candidates, if matching.truncated { " · truncated" } else { "" }));
                    ui.label("Score is the fraction of requested semantic fields matched. It is not a probability or an approval.");
                    selector_summary_ui(ui, &matching.selector, "semantic-selector-json");
                    egui::ScrollArea::horizontal().id_salt("candidate-scroll").show(ui, |ui| {
                        egui::Grid::new("candidate-table").striped(true).show(ui, |ui| {
                            for heading in ["Control", "Role / name", "Matched", "Score", "Missing", "Enabled / editable"] { ui.strong(heading); } ui.end_row();
                            for candidate in &matching.candidates {
                                ui.label(&candidate.node_id); ui.label(format!("{} / {}", candidate.role, candidate.name));
                                ui.label(format!("{} / {}", candidate.matched_fields, candidate.required_fields));
                                ui.label(format!("{:.0}%", candidate.score * 100.0)); ui.label(candidate.missing.join(", "));
                                ui.label(format!("{} / {}", candidate.enabled, candidate.editable)); ui.end_row();
                            }
                        });
                    });
                });
            }
        }
        if let Some(control) = control {
            self.submit_control(control);
        }
        if return_to_latest {
            self.show_latest_frame();
        }
        if human {
            self.human_action();
        }
        if assist {
            self.request(
                "jarvis.run.assist",
                json!({"run_id": self.run_id}),
                &self.run_id.clone(),
            );
        }
        if cancel_assist {
            self.request(
                "jarvis.run.assist.cancel",
                json!({"run_id": self.run_id}),
                &self.run_id.clone(),
            );
        }
        ui.separator();
        ui.heading("Before · action · after timeline");
        let matched = if self.timeline_paged || self.timeline_filter.is_filtered() {
            self.matched_records
        } else {
            self.total_records
        };
        if self.timeline_paged || self.timeline_filter.is_filtered() {
            let start = if self.records.is_empty() {
                0
            } else {
                self.records_offset + 1
            };
            let end = self.records_offset + self.records.len();
            ui.label(format!(
                "Showing {start}–{end} of {matched} matching records ({} total)",
                self.total_records
            ));
        } else {
            ui.label(format!(
                "{} of {} records loaded",
                self.records.len(),
                self.total_records
            ));
        }
        let mut query_timeline = false;
        self.live_timeline.sync(&self.records, self.records_offset);
        let facets = self
            .timeline_facets
            .as_ref()
            .unwrap_or_else(|| self.live_timeline.fallback_facets());
        ui.group(|ui| {
            ui.horizontal_wrapped(|ui| {
                editable_text(
                    ui,
                    "Search",
                    "timeline-query",
                    &mut self.timeline_filter.query,
                    128,
                    false,
                );
                if facet_combo_box(
                    ui,
                    "timeline-kind",
                    "Kind",
                    &mut self.timeline_filter.kind,
                    &facets.kinds,
                ) {
                    self.timeline_filter.offset = 0;
                    self.selected_record = None;
                    query_timeline = true;
                }
                if facet_combo_box(
                    ui,
                    "timeline-stage",
                    "Stage",
                    &mut self.timeline_filter.stage,
                    &facets.stages,
                ) {
                    self.timeline_filter.offset = 0;
                    self.selected_record = None;
                    query_timeline = true;
                }
                if facet_combo_box(
                    ui,
                    "timeline-actor",
                    "Actor",
                    &mut self.timeline_filter.actor,
                    &facets.actors,
                ) {
                    self.timeline_filter.offset = 0;
                    self.selected_record = None;
                    query_timeline = true;
                }
                editable_text(
                    ui,
                    "Epoch",
                    "timeline-epoch",
                    &mut self.timeline_filter.epoch,
                    20,
                    false,
                );
                if ui
                    .checkbox(&mut self.timeline_filter.refusals_only, "Refusals only")
                    .changed()
                {
                    self.timeline_filter.offset = 0;
                    query_timeline = true;
                }
            });
            let epoch_err = self.timeline_filter.parsed_epoch().err();
            if let Some(err) = &epoch_err {
                ui.colored_label(egui::Color32::RED, err);
            }
            ui.horizontal(|ui| {
                if ui
                    .add_enabled(epoch_err.is_none(), egui::Button::new("Apply filters"))
                    .clicked()
                {
                    self.timeline_filter.offset = 0;
                    self.selected_record = None;
                    query_timeline = true;
                }
                if ui.button("Clear filters").clicked() {
                    self.timeline_filter = TimelineFilter::default();
                    self.selected_record = None;
                    self.timeline_paged = self.total_records > MAX_RECORDS;
                    query_timeline = true;
                }
                if ui
                    .add_enabled(
                        self.timeline_filter.offset > 0 && epoch_err.is_none(),
                        egui::Button::new("Previous page"),
                    )
                    .clicked()
                {
                    self.timeline_filter.offset = self
                        .timeline_filter
                        .offset
                        .saturating_sub(TIMELINE_PAGE_SIZE);
                    self.selected_record = None;
                    query_timeline = true;
                }
                let has_next = self.records_offset + self.records.len() < matched;
                if ui
                    .add_enabled(
                        has_next && epoch_err.is_none(),
                        egui::Button::new("Next page"),
                    )
                    .clicked()
                {
                    self.timeline_filter.offset = self.records_offset + TIMELINE_PAGE_SIZE;
                    self.selected_record = None;
                    query_timeline = true;
                }
            });
        });
        if query_timeline {
            self.next_poll = Instant::now() + Duration::from_millis(600);
            self.request_run_get();
        }
        if ui.button("Show latest captured frame").clicked() {
            self.show_latest_frame();
        }
        let stepper = TimelineStepper {
            id_salt: "timeline",
            max_height: 260.0,
            empty_message: "No timeline records match the active filters.",
            keyboard_enabled: self.anchor_studio.is_none(),
        };
        let step_resp = stepper.show(
            ui,
            self.live_timeline.row_labels(),
            &mut self.selected_record,
        );
        if step_resp.selection_changed
            && let Some(index) = self.selected_record
        {
            frame_id = self.select_timeline_record(index);
        }
        if let Some(index) = self.selected_record
            && let Some(record) = self.records.get(index)
        {
            ui.heading("Selected record / refusal inspector");
            selected_record_summary_ui(ui, record);
            if let Some(after) = &record.observation {
                if let Some(before) = self
                    .live_timeline
                    .preceding_observation_index(index)
                    .and_then(|prev_idx| self.records.get(prev_idx))
                    .and_then(|r| r.observation.as_ref())
                {
                    ui.heading("Accessibility changes since the preceding capture");
                    ui.small(format!(
                        "{} → {}",
                        before.observation_id, after.observation_id
                    ));
                    match self.diff_cache.get_or_compute(before, after) {
                        Ok(changes) => {
                            ui.label(format!(
                                "{} of {} changes shown",
                                changes.rows.len(),
                                changes.total
                            ));
                            if changes.total == 0 {
                                ui.label("No changes in the compared accessibility fields.");
                            }
                            for row in &changes.rows {
                                ui.label(row);
                            }
                        }
                        Err(error) => {
                            ui.label(error);
                        }
                    }
                } else {
                    ui.label("No preceding captured tree is available for comparison.");
                }
            }
        }
        if let Some(id) = frame_id {
            self.request_frame(id);
        }
        self.frame_ui(ui);
        self.anchor_ui(ui);
        let mut refusal_selected_index = None;
        egui::CollapsingHeader::new("Refusals and unresolved outcomes").show(ui, |ui| {
            let mut any = false;
            for (index, record) in self.records.iter().enumerate() {
                if !record.reason.is_empty() || record.kind.contains("refus") {
                    any = true;
                    let label = format!(
                        "{} · {} · {} · epoch {} · {}",
                        self.records_offset + index + 1,
                        record_kind_label(&record.kind),
                        record.action_id,
                        record.epoch,
                        record.reason
                    );
                    if ui
                        .selectable_label(self.selected_record == Some(index), label)
                        .clicked()
                    {
                        refusal_selected_index = Some(index);
                    }
                }
            }
            if !any {
                ui.label("No refusals or unresolved outcomes in the loaded timeline page.");
            }
        });
        if let Some(index) = refusal_selected_index
            && let Some(id) = self.select_timeline_record(index)
        {
            self.request_frame(id);
        }
    }

    fn run_get_params(&self) -> Result<Value, String> {
        let mut params = Map::new();
        params.insert("run_id".into(), Value::String(self.run_id.clone()));
        let use_paged = self.timeline_paged
            || self.timeline_filter.is_filtered()
            || self.timeline_filter.offset > 0
            || self.total_records > MAX_RECORDS;
        if use_paged {
            params.insert("offset".into(), json!(self.timeline_filter.offset));
            params.insert("limit".into(), json!(TIMELINE_PAGE_SIZE));
            let query = self.timeline_filter.query.trim();
            if !query.is_empty() {
                params.insert("query".into(), Value::String(query.into()));
            }
            let kind = self.timeline_filter.kind.trim();
            if !kind.is_empty() {
                params.insert("kind".into(), Value::String(kind.into()));
            }
            let stage = self.timeline_filter.stage.trim();
            if !stage.is_empty() {
                params.insert("stage".into(), Value::String(stage.into()));
            }
            let actor = self.timeline_filter.actor.trim();
            if !actor.is_empty() {
                params.insert("actor".into(), Value::String(actor.into()));
            }
            if let Some(epoch) = self.timeline_filter.parsed_epoch()? {
                params.insert("epoch".into(), json!(epoch));
            }
            if self.timeline_filter.refusals_only {
                params.insert("refusals_only".into(), Value::Bool(true));
            }
        } else {
            params.insert("cursor_records".into(), json!(self.records.len()));
        }
        if self.selected_record.is_none()
            && let Some((obs_id, _)) = &self.texture
            && !obs_id.is_empty()
        {
            params.insert("known_observation_id".into(), Value::String(obs_id.clone()));
        }
        Ok(Value::Object(params))
    }

    fn request_run_get(&mut self) -> bool {
        if self.run_id.is_empty() {
            return false;
        }
        match self.run_get_params() {
            Ok(params) => {
                let id = self.run_id.clone();
                self.request("jarvis.run.get", params, &id)
            }
            Err(err) => {
                self.error = err;
                false
            }
        }
    }

    fn select_run_in_place(&mut self, id: String) {
        self.run_id = id;
        self.run = None;
        self.snapshot_valid = false;
        self.records.clear();
        self.timeline_facets = None;
        self.live_timeline.clear();
        self.diff_cache.clear();
        self.total_records = 0;
        self.matched_records = 0;
        self.records_offset = 0;
        self.timeline_paged = false;
        self.timeline_filter = TimelineFilter::default();
        self.selected_record = None;
        self.frame_slot = FrameSlot::Current;
        self.texture = None;
        self.displayed_observation = None;
        self.frame_cache.clear();
        self.desired_frame = None;
        self.evidence.reset();
        self.control_pending = None;
        self.selected_node.clear();
        self.picked_node_id = None;
        self.hovered_node_id = None;
        self.pick_target_key.clear();
        self.tree_search.clear();
        self.human_text.clear();
        self.run_assisted = false;
        self.next_poll = Instant::now();
    }

    fn select_run(&mut self, id: String) {
        self.select_run_in_place(id);
        self.tab = Tab::Run;
    }

    fn approval_card_ui(
        &self,
        ui: &mut egui::Ui,
        run: &RunSnapshot,
        idle: bool,
        salt: &str,
    ) -> (Option<Result<Control, String>>, bool) {
        let mut control = None;
        let mut refresh_latest = false;
        let visual_frame_ready = run.visual_anchor().is_none()
            || (self.selected_record.is_none()
                && self
                    .texture
                    .as_ref()
                    .is_some_and(|(id, _)| id == &run.state.observation.id));

        ui.group(|ui| {
            // 1. Action-first summary: step action, target, business effect, and window fields
            ui.horizontal_wrapped(|ui| {
                if let Some(capability) = &run.capability
                    && let Some(step) = capability.steps.get(run.state.step_index)
                {
                    ui.strong(format!("{} → {}", step.kind, step.target));
                    if !step.effect.is_empty() {
                        let (fill, text) = if step.effect == "change" {
                            (
                                egui::Color32::from_rgb(255, 220, 195),
                                egui::Color32::from_rgb(110, 57, 0),
                            )
                        } else {
                            (
                                egui::Color32::from_rgb(236, 238, 243),
                                egui::Color32::from_rgb(67, 70, 85),
                            )
                        };
                        egui::Frame::new()
                            .fill(fill)
                            .corner_radius(egui::CornerRadius::same(4))
                            .inner_margin(egui::Margin::symmetric(6, 2))
                            .show(ui, |ui| {
                                ui.label(
                                    egui::RichText::new(format!("effect: {}", step.effect))
                                        .small()
                                        .color(text),
                                );
                            });
                    }
                } else {
                    ui.strong("Pending action approval");
                }
            });
            ui.small("Review the target and captured state before approving this one action.");
            if let Some(observation) = &run.observation {
                ui.separator();
                ui.label(format!("Current window: {}", observation.window.title));
                for node in &observation.nodes {
                    if let Some(value) = &node.value
                        && node.role == "text_field"
                    {
                        ui.label(format!("{}: {}", node.name, value));
                    }
                }
            }

            // 2. Magnified visual match preview
            if let Some(anchor) = run.visual_anchor() {
                ui.separator();
                ui.strong("Matched target crop");
                ui.small("Visual click · human approval required");
                if let Some(visual) = &run.state.observation.visual {
                    ui.small(format!(
                        "Matched crop x={} y={} width={} height={}; click offset {},{}",
                        visual.matched.x,
                        visual.matched.y,
                        visual.matched.width,
                        visual.matched.height,
                        anchor.click.x,
                        anchor.click.y
                    ));
                    if visual_frame_ready && let Some((_, texture)) = &self.texture {
                        let width = anchor.frame_width.max(1) as f32;
                        let height = anchor.frame_height.max(1) as f32;
                        let uv = egui::Rect::from_min_max(
                            egui::pos2(
                                visual.matched.x as f32 / width,
                                visual.matched.y as f32 / height,
                            ),
                            egui::pos2(
                                visual.matched.x.saturating_add(visual.matched.width) as f32
                                    / width,
                                visual.matched.y.saturating_add(visual.matched.height) as f32
                                    / height,
                            ),
                        );
                        ui.add(egui::Image::new(texture).uv(uv).fit_to_exact_size(
                            egui::vec2(anchor.width as f32 * 2.0, anchor.height as f32 * 2.0),
                        ));
                    }
                }
                if !visual_frame_ready {
                    ui.colored_label(
                        egui::Color32::from_rgb(130, 69, 0),
                        "Show the latest decoded capture before approving this visual click.",
                    );
                    if ui.button("Return to latest capture").clicked() {
                        refresh_latest = true;
                    }
                }
                ui.small("The worker rechecks the exact pixels, geometry and input recipient after approval. Any uncertainty refuses dispatch.");
            }

            // 3. Collapsed Binding details for raw IDs
            ui.separator();
            egui::CollapsingHeader::new("Binding details")
                .id_salt((salt, "binding-details"))
                .default_open(false)
                .show(ui, |ui| {
                    ui.monospace(format!(
                        "Run {}\nAction {}\nObservation {}\nTarget {}\nEpoch {}",
                        run.run_id,
                        run.pending_action_id,
                        run.state.observation.id,
                        run.state.observation.target_id,
                        run.state.epoch
                    ));
                    if let Some(anchor) = run.visual_anchor() {
                        ui.small(format!("Template SHA-256 {}", anchor.sha256));
                    }
                    if let Some(visual) = &run.state.observation.visual {
                        ui.small(format!(
                            "Reviewed sanitized frame SHA-256 {}",
                            visual.frame_sha256
                        ));
                    }
                });

            // 4. Distinct high-contrast Approve and Deny buttons
            ui.add_space(6.0);
            let approve_btn = egui::Button::new(
                egui::RichText::new("Approve this action").color(egui::Color32::WHITE),
            )
            .fill(egui::Color32::from_rgb(0, 108, 74));
            let deny_btn = egui::Button::new(
                egui::RichText::new("Deny this action")
                    .color(egui::Color32::from_rgb(186, 26, 26)),
            )
            .fill(egui::Color32::from_rgb(255, 248, 248))
            .stroke(egui::Stroke::new(
                1.0,
                egui::Color32::from_rgb(186, 26, 26),
            ));
            ui.horizontal(|ui| {
                if ui
                    .add_enabled(
                        idle && visual_frame_ready && run.approval("approve").is_ok(),
                        approve_btn,
                    )
                    .clicked()
                {
                    control = Some(run.approval("approve"));
                }
                if ui
                    .add_enabled(idle && run.approval("deny").is_ok(), deny_btn)
                    .clicked()
                {
                    control = Some(run.approval("deny"));
                }
            });
        });

        (control, refresh_latest)
    }

    fn approval_drawer_ui(&mut self, ui: &mut egui::Ui) {
        let pending_count = self.pending_approval_count();
        ui.horizontal(|ui| {
            ui.heading(format!("Approval queue ({pending_count})"));
            ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                if ui.button("Close").clicked() {
                    self.approval_drawer_open = false;
                }
            });
        });
        ui.separator();

        let awaiting: Vec<(String, String, u64)> = self
            .pending_approval_runs()
            .into_iter()
            .map(|r| (r.run_id.clone(), r.state.session_id.clone(), r.state.epoch))
            .collect();

        let mut select_id = None;
        if !awaiting.is_empty() {
            ui.small("Awaiting approval runs (select to fetch a fresh bound snapshot):");
            for (run_id, session_id, epoch) in &awaiting {
                let selected = self.run_id == *run_id;
                let label = format!("{run_id} · {session_id} · epoch {epoch}");
                if ui.selectable_label(selected, label).clicked() {
                    select_id = Some(run_id.clone());
                }
            }
            ui.separator();
        }
        if let Some(id) = select_id {
            self.select_run_in_place(id);
        }

        let mut control = None;
        let mut refresh_latest = false;
        let idle = self.is_connected()
            && self.snapshot_valid
            && !self.busy("jarvis.run.control")
            && self.control_pending.is_none();

        egui::ScrollArea::vertical()
            .id_salt("approval-drawer-scroll")
            .show(ui, |ui| {
                if let Some(run) = &self.run {
                    if run.state.phase == "awaiting_approval" && !run.finished {
                        let (card_control, card_refresh) =
                            self.approval_card_ui(ui, run, idle, "drawer");
                        control = card_control;
                        refresh_latest = card_refresh;
                    } else if awaiting.is_empty() {
                        ui.label("No runs are currently awaiting approval.");
                        ui.small(format!("Selected run {}: {}", run.run_id, run_status(run)));
                    } else {
                        ui.label("Select an awaiting run above to fetch a fresh bound snapshot.");
                    }
                } else if !self.run_id.is_empty() {
                    ui.label(format!(
                        "Fetching a fresh bound snapshot for {}…",
                        self.run_id
                    ));
                    ui.small(
                        "Approve and Deny stay disabled until a valid current snapshot arrives.",
                    );
                } else {
                    ui.label("No runs are currently awaiting approval.");
                }
            });

        if let Some(control) = control {
            self.submit_control(control);
        }
        if refresh_latest {
            self.show_latest_frame();
        }
    }

    fn anchor_studio_ui(&mut self, ui: &mut egui::Ui) {
        let live_capture_valid =
            self.anchor_studio
                .as_ref()
                .is_some_and(|studio| match &studio.mode {
                    StudioMode::CreateNew {
                        run_id,
                        observation_id,
                        epoch,
                    } => {
                        self.snapshot_valid
                            && self.run.as_ref().is_some_and(|run| {
                                !run.finished
                                    && run.run_id == *run_id
                                    && run.observation.as_ref().is_some_and(|o| {
                                        o.complete
                                            && o.observation_id == *observation_id
                                            && o.epoch == *epoch
                                            && o.epoch == run.state.epoch
                                    })
                            })
                    }
                    StudioMode::EditExisting { .. } => true,
                });
        let editor_ready = self.session.editor.is_some();
        let anchor_busy = self.busy("jarvis.anchor.create");
        let texture = self.texture.as_ref();

        let action = if let Some(studio) = &mut self.anchor_studio {
            studio.ui(ui, texture, live_capture_valid, editor_ready, anchor_busy)
        } else {
            StudioAction::None
        };

        // Keep Workbench draft fields synchronized in CreateNew mode
        if let Some(studio) = &self.anchor_studio
            && matches!(studio.mode, StudioMode::CreateNew { .. })
        {
            self.anchor_key = studio.target_key.clone();
            self.anchor_crop = studio.crop.clone();
            self.anchor_search = studio.search.clone();
            self.anchor_click = studio.click.clone();
        }

        match action {
            StudioAction::None => {}
            StudioAction::Close => {
                self.anchor_studio = None;
            }
            StudioAction::CreateAnchor {
                run_id,
                observation_id,
                epoch,
                key,
                crop,
                search,
                click,
            } => {
                self.anchor_key = key.clone();
                self.anchor_crop = crop.clone();
                self.anchor_search = search.clone();
                self.anchor_click = click.clone();
                self.request(
                    "jarvis.anchor.create",
                    json!({
                        "run_id": run_id,
                        "observation_id": observation_id,
                        "epoch": epoch,
                        "crop": crop,
                        "search": search,
                        "click": click,
                    }),
                    &key,
                );
            }
            StudioAction::SaveExisting { key, search, click } => {
                match self.session.update_visual_anchor(&key, search, click) {
                    Ok(()) => {
                        self.compiler_error.clear();
                        self.notice =
                            "Capability source changed. Compile before invoking or promoting."
                                .into();
                        self.anchor_studio = None;
                    }
                    Err(error) => {
                        self.error = error;
                    }
                }
            }
        }
    }

    fn sessions_ui(&mut self, ui: &mut egui::Ui) {
        let owner = if self.run_list.desktop_owner.is_empty() {
            "No active owner"
        } else {
            self.run_list.desktop_owner.as_str()
        };
        match self.run_list_updated {
            None => {
                ui.label("Desktop input owner: awaiting registry snapshot");
            }
            Some(updated) => {
                ui.label(format!(
                    "Desktop input owner: {owner}{}",
                    if updated.elapsed() > Duration::from_secs(3) {
                        " (last known; registry snapshot is stale)"
                    } else {
                        ""
                    }
                ));
            }
        }
        let mut selected = None;
        let count = self
            .run_list
            .runs
            .iter()
            .filter(|r| !r.finished && r.state.phase == "awaiting_approval")
            .count();
        ui.label(format!("Approval queue: {count} awaiting review. Select a run to obtain a fresh bound approval request."));
        egui::CollapsingHeader::new("Sessions and run history")
            .default_open(true)
            .show(ui, |ui| {
                ui.label(format!(
                    "{} of {} runs shown",
                    self.run_list.runs.len(),
                    self.run_list.total_runs
                ));
                egui::ScrollArea::vertical()
                    .id_salt("session-history")
                    .max_height(180.0)
                    .show_rows(
                        ui,
                        ui.text_style_height(&egui::TextStyle::Body) + 5.0,
                        self.run_list.runs.len(),
                        |ui, range| {
                            for index in range {
                                let run = &self.run_list.runs[index];
                                let label = format!(
                                    "{} · {}{} · {} · epoch {}",
                                    run.run_id,
                                    phase_label(&run.state.phase),
                                    if run.finished { " (finished)" } else { "" },
                                    run.state.session_id,
                                    run.state.epoch
                                );
                                if ui
                                    .selectable_label(self.run_id == run.run_id, label)
                                    .on_hover_text(format!(
                                        "{}\n{}\n{}",
                                        run.started_at, run.evidence_dir, run.error
                                    ))
                                    .clicked()
                                {
                                    selected = Some(run.run_id.clone());
                                }
                            }
                        },
                    );
            });
        if let Some(id) = selected {
            self.select_run(id);
        }
    }

    fn human_action(&mut self) {
        let result = (|| -> Result<Control, String> {
            let run = self.run.as_ref().ok_or("No active run")?;
            if !run.bound() || run.state.phase != "paused" {
                return Err("Human control requires a paused owned session.".into());
            }
            let observation = run
                .observation
                .as_ref()
                .filter(|o| o.complete && o.epoch == run.state.epoch)
                .ok_or("Fresh paused observation required")?;
            let node = observation
                .nodes
                .iter()
                .find(|n| n.id == self.selected_node && n.enabled)
                .ok_or("Selected target is no longer available")?;
            if !node.actions.contains(&self.human_kind) {
                return Err("The captured control does not advertise this action.".into());
            }
            if self.human_kind == "set_value" && !node.editable {
                return Err("Selected target is read-only.".into());
            }
            Ok(Control {
                kind: "human_act".into(),
                action_id: String::new(),
                observation_id: observation.observation_id.clone(),
                epoch: run.state.epoch,
                action: Some(Action {
                    action_id: format!("{}:human-{}", run.run_id, self.next + 1),
                    observation_id: observation.observation_id.clone(),
                    target_id: node.id.clone(),
                    kind: self.human_kind.clone(),
                    text: (self.human_kind == "set_value").then(|| self.human_text.clone()),
                    effect: "change".into(),
                }),
            })
        })();
        self.submit_control(result);
    }

    fn frame_ui(&mut self, ui: &mut egui::Ui) {
        let selected_record = self
            .selected_record
            .and_then(|idx| self.records.get(idx))
            .cloned();
        let has_linked_frames = selected_record
            .as_ref()
            .is_some_and(|r| r.before_observation_id.is_some() || r.after_observation_id.is_some());
        let loading = self.loading_frame_id().map(str::to_owned);
        let observation = self
            .displayed_observation
            .as_ref()
            .or_else(|| {
                if self.selected_record.is_none() || loading.is_some() {
                    self.run.as_ref().and_then(|r| r.observation.as_ref())
                } else {
                    None
                }
            })
            .map(Arc::clone);
        if observation.is_none() && loading.is_none() && !has_linked_frames {
            return;
        }
        ui.heading("Sanitized native capture");
        if let Some(record) = &selected_record
            && let Some(new_slot) = frame_slot_switcher_ui(ui, record, self.frame_slot)
        {
            self.frame_slot = new_slot;
            if let Some(target_id) = resolve_frame_id(record, new_slot) {
                let already_displayed = self
                    .displayed_observation
                    .as_ref()
                    .is_some_and(|o| o.observation_id == target_id)
                    && self.texture.as_ref().is_some_and(|(id, _)| id == target_id);
                if !already_displayed {
                    self.request_frame(target_id.to_owned());
                }
            }
        }
        if let Some(loading_id) = &loading {
            ui.horizontal(|ui| {
                ui.spinner();
                ui.label(format!("Loading capture {loading_id}…"));
            });
        }
        let Some(observation) = observation else {
            return;
        };
        let scale_note = observation
            .window
            .scale
            .filter(|s| s.is_finite() && *s > 0.0)
            .map(|s| format!(" · scale {s:.2}x"))
            .unwrap_or_default();
        ui.label(format!(
            "{} · epoch {} · {}{}",
            observation.observation_id,
            observation.epoch,
            if observation.complete {
                "complete"
            } else {
                "incomplete"
            },
            scale_note
        ));

        self.frame_cache.ensure(&observation);
        let overlay_ready = self.frame_cache.overlay_ready();
        let mut clicked_node_idx: Option<usize> = None;
        let mut hovered_node_idx: Option<usize> = None;

        if let Some((id, texture)) = &self.texture
            && id == &observation.observation_id
        {
            let size = texture.resolution_vec2()
                * (ui.available_width() / texture.resolution_vec2().x).min(1.0);
            let response = ui.add(
                egui::Image::new(texture)
                    .fit_to_exact_size(size)
                    .sense(egui::Sense::click()),
            );
            let image_rect = response.rect;

            if overlay_ready {
                if let Some(hover_pos) = response.hover_pos()
                    && let Some((px, py)) =
                        screen_pos_to_pixel(hover_pos, &observation.screenshot, image_rect)
                {
                    hovered_node_idx = hit_test_pixel(
                        &observation.nodes,
                        &observation.window,
                        &observation.screenshot,
                        px,
                        py,
                    );
                }
                if response.clicked()
                    && let Some(click_pos) = response.interact_pointer_pos()
                    && let Some((px, py)) =
                        screen_pos_to_pixel(click_pos, &observation.screenshot, image_rect)
                {
                    clicked_node_idx = hit_test_pixel(
                        &observation.nodes,
                        &observation.window,
                        &observation.screenshot,
                        px,
                        py,
                    );
                }

                let painter = ui.painter_at(image_rect);
                if let Some(selected_id) = self.picked_node_id.as_deref()
                    && let Some(idx) = self.frame_cache.node_index_by_id(selected_id)
                    && let Some(node) = observation.nodes.get(idx)
                    && let Some(pbox) =
                        node_pixel_box(node, &observation.window, &observation.screenshot)
                    && let Some(rect) =
                        pixel_box_to_screen_rect(pbox, &observation.screenshot, image_rect)
                {
                    painter.rect_filled(
                        rect,
                        2.0,
                        egui::Color32::from_rgba_unmultiplied(30, 144, 255, 45),
                    );
                    painter.rect_stroke(
                        rect,
                        2.0,
                        egui::Stroke::new(2.0, egui::Color32::from_rgb(30, 144, 255)),
                        egui::StrokeKind::Inside,
                    );
                }
                if let Some(idx) = hovered_node_idx {
                    let node = &observation.nodes[idx];
                    if self.picked_node_id.as_deref() != Some(node.id.as_str())
                        && let Some(pbox) =
                            node_pixel_box(node, &observation.window, &observation.screenshot)
                        && let Some(rect) =
                            pixel_box_to_screen_rect(pbox, &observation.screenshot, image_rect)
                    {
                        painter.rect_filled(
                            rect,
                            2.0,
                            egui::Color32::from_rgba_unmultiplied(255, 193, 7, 40),
                        );
                        painter.rect_stroke(
                            rect,
                            2.0,
                            egui::Stroke::new(2.0, egui::Color32::from_rgb(255, 193, 7)),
                            egui::StrokeKind::Inside,
                        );
                    }
                    let tip = format!(
                        "{} · {} {}",
                        node.role,
                        node.name,
                        node.identifier
                            .as_deref()
                            .filter(|s| !s.is_empty())
                            .map(|id| format!("(#{id})"))
                            .unwrap_or_default()
                    );
                    response.on_hover_text(tip);
                }
            }
        } else {
            ui.label("No decoded screenshot is available for this observation.");
        }

        self.hovered_node_id = hovered_node_idx.map(|idx| observation.nodes[idx].id.clone());
        if let Some(idx) = clicked_node_idx {
            let node = &observation.nodes[idx];
            self.select_picked_node(node);
        }

        if !overlay_ready {
            ui.small("Coordinate overlay unavailable for this capture; use the hierarchical accessibility tree below to pick a target.");
        }
        if !self.image_error.is_empty() {
            ui.label(&self.image_error);
        }

        // Selected node inspector and semantic target picker.
        let picked_index = self
            .picked_node_id
            .as_deref()
            .and_then(|id| self.frame_cache.node_index_by_id(id));
        if let Some(idx) = picked_index {
            let node = &observation.nodes[idx];
            let ancestor = self
                .frame_cache
                .parent_ancestor_name(&observation.nodes, idx);
            ui.group(|ui| {
                ui.label(format!(
                    "Picked element: {} · role={} · name={}{}{}",
                    node.id,
                    node.role,
                    node.name,
                    node.identifier
                        .as_deref()
                        .filter(|s| !s.is_empty())
                        .map(|id| format!(" · identifier={id}"))
                        .unwrap_or_default(),
                    if ancestor.is_empty() {
                        String::new()
                    } else {
                        format!(" · ancestor={ancestor}")
                    }
                ));
                editable_text(
                    ui,
                    "Semantic target key",
                    "pick-target-key",
                    &mut self.pick_target_key,
                    96,
                    false,
                );
                if self.session.editor.is_none() {
                    ui.small("Load or compile a capability in the Editor tab to pick targets.");
                }
                if ui
                    .add_enabled(
                        self.session.editor.is_some(),
                        egui::Button::new("Pick as target"),
                    )
                    .clicked()
                {
                    let key = self.pick_target_key.trim().to_string();
                    let role = node.role.clone();
                    let name = node.name.clone();
                    let identifier = node.identifier.clone().unwrap_or_default();
                    if let Err(err) =
                        self.pick_semantic_target(&key, &role, &name, &identifier, &ancestor)
                    {
                        self.error = err;
                    }
                }
            });
        }

        egui::CollapsingHeader::new("Accessibility tree")
            .default_open(true)
            .show(ui, |ui| {
                editable_text(
                    ui,
                    "Filter nodes",
                    "tree-search",
                    &mut self.tree_search,
                    128,
                    false,
                );
                let search_active = !self.tree_search.trim().is_empty();
                let picked_id = self.picked_node_id.clone();
                let (visible_tree, picked_ancestors) = self.frame_cache.tree_view(
                    &observation,
                    &self.tree_search,
                    picked_id.as_deref(),
                );
                if visible_tree.is_empty() {
                    ui.label("No accessibility nodes match the current filter.");
                } else {
                    let mut tree_clicked: Option<usize> = None;
                    egui::ScrollArea::vertical()
                        .id_salt("a11y-tree")
                        .max_height(260.0)
                        .show(ui, |ui| {
                            for item in visible_tree {
                                render_tree_item(
                                    ui,
                                    item,
                                    &observation.nodes,
                                    picked_id.as_deref(),
                                    picked_ancestors,
                                    search_active,
                                    &mut tree_clicked,
                                );
                            }
                        });
                    if let Some(idx) = tree_clicked {
                        let node = &observation.nodes[idx];
                        self.select_picked_node(node);
                    }
                }
            });
    }

    fn select_picked_node(&mut self, node: &Node) {
        self.picked_node_id = Some(node.id.clone());
        self.selected_node = node.id.clone();
        self.pick_target_key = suggest_target_key(node);
    }

    fn pick_semantic_target(
        &mut self,
        key: &str,
        role: &str,
        name: &str,
        identifier: &str,
        ancestor: &str,
    ) -> Result<(), String> {
        self.session
            .insert_semantic_target(key, role, name, identifier, ancestor)?;
        self.compiler_error.clear();
        self.error.clear();
        self.notice = format!(
            "Semantic target '{key}' added from captured frame. Compile the edited revision before registration or execution."
        );
        self.tab = Tab::Editor;
        Ok(())
    }

    fn anchor_ui(&mut self, ui: &mut egui::Ui) {
        egui::CollapsingHeader::new("Create a visual target from the latest capture").show(ui, |ui| {
            ui.label("Coordinates are pixels in the captured image. The coordinator rejects sensitive-region overlap, invisible or uniform templates, and oversized searches. Every visual click requires a fresh human approval; no input is sent by this editor.");
            let current = self.run.as_ref().and_then(|run| run.observation.as_ref().filter(|o| {
                !run.finished && o.complete && o.epoch == run.state.epoch && self.snapshot_valid
            }).map(|o| (run.run_id.clone(), o.observation_id.clone(), o.epoch, o.screenshot.width, o.screenshot.height)));
            let Some((run_id, observation_id, epoch, width, height)) = current else {
                ui.label("A complete current capture from an active run is required. Pause and capture the attached session before choosing an anchor.");
                return;
            };
            ui.label(format!("Source {observation_id} · {width}×{height} pixels"));
            if ui.button("Open Anchor Studio").clicked() {
                self.anchor_studio = Some(AnchorStudio::create_new(
                    run_id.clone(),
                    observation_id.clone(),
                    epoch,
                    width,
                    height,
                    self.anchor_key.clone(),
                    self.anchor_crop.clone(),
                    self.anchor_search.clone(),
                    self.anchor_click.clone(),
                ));
            }
            editable_text(ui, "New visual target key", "anchor-key", &mut self.anchor_key, 96, false);
            rect_ui(ui, "Template crop (8–128 pixels per side)", &mut self.anchor_crop, width, height);
            rect_ui(ui, "Bounded search region", &mut self.anchor_search, width, height);
            ui.horizontal(|ui| {
                let label = ui.label("Click X inside template");
                ui.add(egui::DragValue::new(&mut self.anchor_click.x).range(0..=127)).labelled_by(label.id);
                let label = ui.label("Click Y inside template");
                ui.add(egui::DragValue::new(&mut self.anchor_click.y).range(0..=127)).labelled_by(label.id);
            });
            if self.session.editor.is_none() || self.session.forms_stale {
                ui.label("Load or compile a valid capability to receive this target.");
            }
            if ui
                .add_enabled(
                    self.session.editor.is_some()
                        && !self.session.forms_stale
                        && !self.busy("jarvis.anchor.create"),
                    egui::Button::new("Create and insert visual anchor"),
                )
                .clicked()
            {
                let key = self.anchor_key.clone();
                self.request("jarvis.anchor.create", json!({"run_id":run_id,"observation_id":observation_id,"epoch":epoch,"crop":self.anchor_crop,"search":self.anchor_search,"click":self.anchor_click}), &key);
            }
        });
    }

    fn diagnostic(&self) -> Option<&DoctorReport> {
        self.doctor
            .value()
            .and_then(|payload| payload.parsed.as_ref())
    }

    fn discovery_ui(&mut self, ui: &mut egui::Ui) {
        ui.heading("Discover a reusable workflow");
        ui.label("Discovery uses the configured Gemini provider and the approved native session. Review and compile its proposed capability before promotion.");
        let gemini_configured = self.diagnostic().is_some_and(|diag| diag.gemini_configured);
        let gemini_detail = self
            .diagnostic()
            .and_then(DoctorReport::gemini_check)
            .map(|check| check.detail.clone());
        egui::Frame::group(ui.style()).show(ui, |ui| {
            ui.horizontal_wrapped(|ui| {
                if gemini_configured {
                    ui.colored_label(
                        egui::Color32::from_rgb(30, 140, 60),
                        "Gemini credential: configured",
                    );
                } else if self.diagnostic().is_some() {
                    let msg = gemini_detail
                        .unwrap_or_else(|| "Gemini credential is not configured.".into());
                    ui.colored_label(
                        egui::Color32::from_rgb(185, 115, 10),
                        format!("Warning: {msg}"),
                    );
                    if ui.button("Configure Gemini key").clicked() {
                        self.tab = Tab::Diagnostics;
                    }
                } else if self.busy("jarvis.doctor") {
                    ui.label("Checking Gemini credential status…");
                    if ui.button("Configure Gemini key").clicked() {
                        self.tab = Tab::Diagnostics;
                    }
                } else {
                    ui.colored_label(
                        egui::Color32::from_rgb(185, 115, 10),
                        "Warning: Gemini credential status has not been verified.",
                    );
                    if ui.button("Configure Gemini key").clicked() {
                        self.tab = Tab::Diagnostics;
                    }
                }
            });
        });
        self.target_inputs_ui(ui);
        editable_text(
            ui,
            "Discovery task",
            "discovery-task",
            &mut self.discovery_task,
            65536,
            false,
        );
        editable_text(
            ui,
            "Discovery member ID",
            "discovery-member",
            &mut self.discovery_member,
            64,
            true,
        );
        ui.small("The synthetic example defaults to member M-1001.");
        editable_text(
            ui,
            "Discovery subaccount name (optional)",
            "discovery-subaccount",
            &mut self.discovery_subaccount,
            64,
            false,
        );
        let discovery_gate = gates::start_discovery(StartDiscoveryGateInput {
            gemini_configured,
            task_empty: self.discovery_task.trim().is_empty(),
            discovery_finished: self.discovery_finished,
            active_run_unfinished: self.run.as_ref().is_some_and(|r| !r.finished),
            discovery_start_busy: self.busy("jarvis.discovery.start"),
        });
        if gates::gated_button(ui, "Start discovery", &discovery_gate).clicked() {
            match self.discovery_inputs() {
                Ok(mut params) => {
                    params["task"] = json!(self.discovery_task);
                    self.request("jarvis.discovery.start", params, "");
                }
                Err(error) => self.error = error,
            }
        }
        if ui
            .add_enabled(
                !self.discovery_finished && !self.discovery_id.is_empty(),
                egui::Button::new("Cancel discovery"),
            )
            .clicked()
        {
            let epoch = self
                .discovery
                .value()
                .and_then(|payload| {
                    payload.parsed.as_ref().map(|d| d.state.epoch).or_else(|| {
                        payload
                            .raw
                            .get("state")
                            .and_then(|s| s.get("epoch"))
                            .and_then(Value::as_u64)
                    })
                })
                .unwrap_or(0);
            self.request(
                "jarvis.run.control",
                json!({"run_id":self.discovery_id,"control":{"kind":"cancel","epoch":epoch}}),
                "",
            );
        }
        async_status_ui(ui, &self.discovery);
        discovery_status_ui(ui, self.discovery.value());
        if !self.discovery_id.is_empty() && ui.button("Inspect live discovery session").clicked() {
            self.select_run(self.discovery_id.clone());
        }
        let published = self.discovery.value().and_then(|payload| {
            let (id, revision) = if let Some(cap) = payload
                .parsed
                .as_ref()
                .and_then(|d| d.capability.as_ref())
                .filter(|c| !c.id.is_empty() && !c.revision.is_empty())
            {
                (cap.id.as_str(), cap.revision.as_str())
            } else {
                let c = payload.raw.get("capability")?;
                (c.get("id")?.as_str()?, c.get("revision")?.as_str()?)
            };
            self.entries
                .iter()
                .find(|entry| entry.id == id && entry.revision == revision)
                .cloned()
        });
        if let Some(entry) = published
            && ui.button("Review discovered revision in editor").clicked()
        {
            self.request_transition(PendingTransition::ReviewDiscoveredEntry(entry), ui.ctx());
        }
    }

    fn discovery_inputs(&self) -> Result<Value, String> {
        if self.discovery_member.trim().is_empty() {
            return Err("A member ID is required for bank discovery.".into());
        }
        let mut params = json!({"tenant":self.tenant,"inputs":{"member_id":{"type":"string","text":self.discovery_member}}});
        if !self.discovery_subaccount.is_empty() {
            params["inputs"]["subaccount_name"] =
                json!({"type":"string","text":self.discovery_subaccount});
        }
        if !self.pid.is_empty() {
            let pid = self
                .pid
                .parse::<u32>()
                .map_err(|_| "Target PID must be positive")?;
            if pid == 0 {
                return Err("Target PID must be positive".into());
            }
            params["pid"] = json!(pid);
        }
        Ok(params)
    }

    fn diagnostics_ui(&mut self, ui: &mut egui::Ui) {
        self.launch_paths_ui(ui);
        ui.separator();
        ui.heading("Backend logs");
        ui.horizontal(|ui| {
            let toggle = if self.logs_open {
                "Collapse logs drawer"
            } else {
                "Open logs drawer"
            };
            if ui.button(toggle).clicked() {
                if self.logs_open {
                    self.logs_open = false;
                } else {
                    self.open_logs_drawer(false);
                }
            }
            if ui
                .selectable_label(self.log_source == LogSource::Durable, "Durable log")
                .clicked()
            {
                self.log_source = LogSource::Durable;
                if self.durable_logs.is_empty() && !self.durable_log_loading {
                    self.refresh_durable_logs();
                }
            }
            if ui
                .selectable_label(self.log_source == LogSource::Stderr, "Process stderr")
                .clicked()
            {
                self.log_source = LogSource::Stderr;
            }
            if ui
                .add_enabled(
                    !self.durable_log_loading,
                    egui::Button::new("Refresh durable logs"),
                )
                .clicked()
            {
                self.refresh_durable_logs();
            }
        });
        ui.separator();
        ui.heading("Diagnostics");
        let button_label = if self.doctor.value().is_some() {
            "Re-check"
        } else {
            "Run doctor"
        };
        if self.action_button(ui, button_label, "Running doctor…", "jarvis.doctor", true) {
            self.request("jarvis.doctor", json!({}), "");
        }
        async_status_ui(ui, &self.doctor);
        doctor_checklist_ui(ui, self.doctor.value());
        if let Some(diagnostic) = self
            .doctor
            .value()
            .and_then(|payload| payload.parsed.clone())
        {
            ui.horizontal_wrapped(|ui| {
                if diagnostic.has_core_failures() {
                    ui.colored_label(
                        egui::Color32::from_rgb(180, 40, 35),
                        "Host readiness: action required",
                    );
                } else {
                    ui.colored_label(
                        egui::Color32::from_rgb(30, 140, 60),
                        "Host readiness: ready",
                    );
                }
                if !diagnostic.platform.is_empty() {
                    ui.small(format!(
                        "{} · qualification: {}",
                        platform_label(&diagnostic.platform, &diagnostic.architecture),
                        qualification_label(&diagnostic.qualification)
                    ));
                }
            });
            if diagnostic.checks.is_empty() {
                ui.label("The backend did not return structured readiness checks. Expand Raw diagnostic JSON below.");
            } else {
                for check in &diagnostic.checks {
                    egui::Frame::group(ui.style()).show(ui, |ui| {
                        ui.horizontal_wrapped(|ui| {
                            let (badge, color) = match check.status.as_str() {
                                "pass" => ("PASS", egui::Color32::from_rgb(30, 140, 60)),
                                "warn" => ("WARN", egui::Color32::from_rgb(185, 115, 10)),
                                _ => ("FAIL", egui::Color32::from_rgb(180, 40, 35)),
                            };
                            ui.colored_label(color, format!("[{badge}]"));
                            let title = if check.label.is_empty() {
                                check.id.as_str()
                            } else {
                                check.label.as_str()
                            };
                            ui.strong(title);
                            if !check.scope.is_empty() {
                                ui.small(format!("({})", check.scope));
                            }
                        });
                        if !check.detail.is_empty() {
                            ui.label(&check.detail);
                        }
                        if !check.remediation.is_empty() && check.status != "pass" {
                            ui.small(format!("Remediation: {}", check.remediation));
                        }
                    });
                }
            }
        } else if self.busy("jarvis.doctor") {
            ui.label("Running host readiness checks…");
        }
        ui.separator();
        ui.group(|ui| {
            ui.heading("Gemini credential");
            ui.label("The backend keeps this credential in memory. Sending it clears this field; request payloads are never logged and captured stderr is redacted in memory only.");
            editable_text(
                ui,
                "Gemini API key",
                "gemini-key",
                &mut self.key,
                16384,
                true,
            );
            if self.action_button(
                ui,
                "Set session credential",
                "Setting credential…",
                "jarvis.key.set",
                !self.key.is_empty(),
            ) {
                self.send_key();
            }
        });
        ui.separator();
        ui.heading("Backend stderr (in-memory)");
        ui.label("Recent backend stderr lines are kept in a bounded in-memory ring buffer (up to 200 lines / 16 KiB) and are never written to disk.");
        let stderr_lines = self.stderr.snapshot().0;
        if ui
            .add_enabled(!stderr_lines.is_empty(), egui::Button::new("Copy stderr"))
            .clicked()
        {
            ui.ctx().copy_text(stderr_lines.join("\n"));
        }
        if stderr_lines.is_empty() {
            ui.small("No backend stderr output recorded.");
        } else {
            let text = stderr_lines.join("\n");
            egui::ScrollArea::vertical()
                .id_salt("backend-stderr")
                .max_height(220.0)
                .show(ui, |ui| {
                    ui.monospace(text);
                });
        }
    }

    fn send_key(&mut self) {
        let key = std::mem::take(&mut self.key);
        self.request("jarvis.key.set", json!({"key":key}), "");
    }

    fn inputs_ui(&mut self, ui: &mut egui::Ui) {
        ui.heading("Inputs");
        ui.label("Manage non-bank sensitive input catalogs stored on the host. Stored values are never displayed in plaintext; saving clears the masked field immediately.");
        ui.horizontal(|ui| {
            if ui
                .add_enabled(
                    !self.busy("jarvis.inputs.profiles"),
                    egui::Button::new("Refresh profiles"),
                )
                .clicked()
            {
                self.request("jarvis.inputs.profiles", json!({}), "");
            }
            if !self.selected_inputs_app.is_empty()
                && ui
                    .add_enabled(
                        !self.busy("jarvis.inputs.list-keys"),
                        egui::Button::new("Refresh keys"),
                    )
                    .clicked()
            {
                let app = self.selected_inputs_app.clone();
                self.request("jarvis.inputs.list-keys", json!({"application":app}), &app);
            }
        });
        if self.inputs_profiles.is_empty() {
            ui.label("No inputs profiles discovered.");
            return;
        }
        let previous_app = self.selected_inputs_app.clone();
        ui.horizontal(|ui| {
            ui.label("Profile");
            for profile in &self.inputs_profiles {
                ui.selectable_value(
                    &mut self.selected_inputs_app,
                    profile.application.clone(),
                    &profile.application,
                );
            }
        });
        if self.selected_inputs_app != previous_app {
            self.stored_input_keys.clear();
            self.inputs_drafts.clear();
            let app = self.selected_inputs_app.clone();
            if !app.is_empty() {
                self.request("jarvis.inputs.list-keys", json!({"application":app}), &app);
            }
        }
        let Some(profile) = self
            .inputs_profiles
            .iter()
            .find(|p| p.application == self.selected_inputs_app)
            .cloned()
        else {
            return;
        };
        let put_busy = self.busy("jarvis.inputs.put");
        let delete_busy = self.busy("jarvis.inputs.delete");
        let mut to_put: Option<(String, String, String)> = None;
        let mut to_delete: Option<String> = None;
        for param in &profile.parameters {
            let stored = self.stored_input_keys.contains(&param.name);
            let draft = self.inputs_drafts.entry(param.name.clone()).or_default();
            ui.push_id(&param.name, |ui| {
                ui.group(|ui| {
                    ui.horizontal(|ui| {
                        ui.strong(&param.name);
                        ui.small(&param.kind);
                        ui.label(if stored { "Stored" } else { "Unset" });
                    });
                    editable_text(ui, &param.name, "inputs-secret", draft, 65536, true);
                    ui.horizontal(|ui| {
                        if ui
                            .add_enabled(
                                !draft.trim().is_empty() && !put_busy,
                                egui::Button::new("Save"),
                            )
                            .clicked()
                        {
                            let secret = std::mem::take(draft);
                            to_put = Some((param.name.clone(), param.kind.clone(), secret));
                        }
                        if ui
                            .add_enabled(stored && !delete_busy, egui::Button::new("Delete"))
                            .clicked()
                        {
                            to_delete = Some(param.name.clone());
                        }
                    });
                });
            });
        }
        if let Some((key, kind, secret)) = to_put {
            self.request(
                "jarvis.inputs.put",
                json!({
                    "application": profile.application,
                    "key": key,
                    "value": { "type": kind, "text": secret }
                }),
                &key,
            );
        }
        if let Some(key) = to_delete {
            self.request(
                "jarvis.inputs.delete",
                json!({
                    "application": profile.application,
                    "key": key
                }),
                &key,
            );
        }
    }

    fn evidence_ui(&mut self, ui: &mut egui::Ui) {
        ui.heading("Acceptance evidence");
        if let Some(interrupted) = &self.interrupted_run {
            let dir = if interrupted.evidence_dir.is_empty() {
                "unavailable"
            } else {
                interrupted.evidence_dir.as_str()
            };
            ui.label(format!(
                "Interrupted run {} evidence directory (read-only): {dir}",
                interrupted.run_id
            ));
        }
        if let Some(run) = &self.run {
            ui.label(format!("Evidence directory: {}", run.evidence_dir));
        }
        let run_selected = !self.run_id.is_empty();
        let snapshot_loaded = self.run.is_some();
        let run_finished = self.run.as_ref().is_some_and(|r| r.finished);
        let verify_gate = gates::verify_evidence(run_selected, snapshot_loaded, run_finished);
        let verify = self.gated_action_button(
            ui,
            "Verify recorded evidence",
            "Verifying recorded evidence…",
            "jarvis.evidence.verify",
            &verify_gate,
        );
        gates::gate_hint(ui, None, &verify_gate);
        if verify {
            let id = self.run_id.clone();
            self.request("jarvis.evidence.verify", json!({"run_id":id}), &id);
        }
        async_status_ui(ui, &self.evidence);
        evidence_report_ui(ui, self.evidence.value());
        if Self::path_input_row(
            ui,
            "Export ZIP path",
            "export-path",
            &mut self.export_path,
            "Save as…",
            self.active_dialog.is_some(),
        ) {
            self.open_dialog(DialogTarget::ExportPath, ui.ctx());
        }
        let export_gate = gates::export_evidence(
            run_selected,
            snapshot_loaded,
            run_finished,
            &self.export_path,
        );
        let export = self.gated_action_button(
            ui,
            "Export evidence bundle",
            "Exporting evidence bundle…",
            "jarvis.evidence.export",
            &export_gate,
        );
        gates::gate_hint(ui, None, &export_gate);
        if export {
            let id = self.run_id.clone();
            self.request(
                "jarvis.evidence.export",
                json!({"run_id":id,"destination":self.export_path}),
                &id,
            );
        }
        ui.separator();
        ui.heading("Offline trace inspection & replay");
        ui.label("Replay inspects recorded data without issuing native input or requesting new model output.");
        if Self::path_input_row(
            ui,
            "Trace path",
            "trace-path",
            &mut self.trace_path,
            "Browse…",
            self.active_dialog.is_some(),
        ) {
            self.open_dialog(DialogTarget::TracePath, ui.ctx());
        }
        if self.action_button(
            ui,
            "Load offline trace",
            "Loading offline trace…",
            "jarvis.trace.load",
            true,
        ) {
            self.request("jarvis.trace.load", json!({"path":self.trace_path}), "");
        }
        let replay_gate = gates::replay_trace(
            self.current_compilation(),
            self.capability_path.is_empty(),
            self.trace_path.is_empty(),
        );
        let replay = self.gated_action_button(
            ui,
            "Replay trace & compare final state",
            "Replaying trace…",
            "jarvis.trace.replay",
            &replay_gate,
        );
        gates::gate_hint(ui, None, &replay_gate);
        if replay {
            match self.invocation() {
                Ok(params) => {
                    self.request("jarvis.trace.replay", json!({"path":self.trace_path,"capability_path":self.capability_path,"inputs":params["inputs"]}), "");
                }
                Err(error) => self.error = error,
            }
        }
        async_status_ui(ui, &self.trace_journal);
        async_status_ui(ui, &self.trace_replay);
        trace_summary_ui(
            ui,
            self.trace_journal.value(),
            self.trace_replay.value(),
            &mut self.trace_selected_step,
            &mut self.trace_filter_kind,
            &mut self.trace_filter_query,
            &mut self.offline_timeline,
        );
    }
}

fn render_tree_item(
    ui: &mut egui::Ui,
    item: &TreeItem,
    nodes: &[Node],
    picked_id: Option<&str>,
    picked_ancestors: &HashSet<usize>,
    force_open: bool,
    clicked: &mut Option<usize>,
) {
    let Some(node) = nodes.get(item.node_index) else {
        return;
    };
    let is_selected = picked_id == Some(node.id.as_str());
    let mut label = format!("{} · {}", node.role, node.name);
    if let Some(id) = node.identifier.as_deref().filter(|s| !s.is_empty()) {
        label.push_str(&format!(" (#{id})"));
    }
    if let Some(val) = node.value.as_deref().filter(|s| !s.is_empty()) {
        label.push_str(&format!(" = {val}"));
    }
    if item.children.is_empty() {
        if ui.selectable_label(is_selected, label).clicked() {
            *clicked = Some(item.node_index);
        }
    } else {
        let contains_picked = picked_ancestors.contains(&item.node_index);
        let header_id = ui.make_persistent_id(("a11y-node", &node.id, item.node_index));
        let mut state = egui::collapsing_header::CollapsingState::load_with_default_open(
            ui.ctx(),
            header_id,
            true,
        );
        if force_open || contains_picked {
            state.set_open(true);
        }
        state
            .show_header(ui, |ui| {
                if ui.selectable_label(is_selected, label).clicked() {
                    *clicked = Some(item.node_index);
                }
            })
            .body(|ui| {
                for child in &item.children {
                    render_tree_item(
                        ui,
                        child,
                        nodes,
                        picked_id,
                        picked_ancestors,
                        force_open,
                        clicked,
                    );
                }
            });
    }
}

fn extract_raw_path_args(args: &[String]) -> (String, String) {
    let mut backend = String::new();
    let mut root = String::new();
    for pair in args.chunks(2) {
        if pair.len() != 2 {
            continue;
        }
        match pair[0].as_str() {
            "--backend" if backend.is_empty() => backend = pair[1].clone(),
            "--root" if root.is_empty() => root = pair[1].clone(),
            _ => {}
        }
    }
    (backend, root)
}

pub fn resolve_paths(args: &[String], executable: &Path) -> Result<(PathBuf, PathBuf), String> {
    let mut backend: Option<PathBuf> = None;
    let mut root: Option<PathBuf> = None;
    for pair in args.chunks(2) {
        if pair.len() != 2 {
            return Err("Every flag requires a value; use --help".into());
        }
        match pair[0].as_str() {
            "--backend" if backend.is_none() => {
                backend = Some(
                    PathBuf::from(&pair[1])
                        .canonicalize()
                        .map_err(|e| format!("Invalid --backend path: {e}"))?,
                );
            }
            "--root" if root.is_none() => {
                root = Some(
                    PathBuf::from(&pair[1])
                        .canonicalize()
                        .map_err(|e| format!("Invalid --root path: {e}"))?,
                );
            }
            _ => return Err("Unknown or repeated flag; use --help".into()),
        }
    }
    let root = match root {
        Some(root) => root,
        None => {
            let inferred = match &backend {
                Some(backend) => backend
                    .parent()
                    .filter(|dir| dir.file_name().is_some_and(|name| name == "build"))
                    .and_then(Path::parent),
                None => package_root(executable),
            };
            inferred
                .ok_or_else(|| {
                    "Cannot infer product root from executable location; pass --root and --backend"
                        .to_owned()
                })?
                .canonicalize()
                .map_err(|e| format!("Cannot resolve inferred product root: {e}"))?
        }
    };
    let backend = match backend {
        Some(backend) => backend,
        None => root
            .join("build")
            .join(format!("jarvis{}", std::env::consts::EXE_SUFFIX))
            .canonicalize()
            .map_err(|e| format!("Cannot resolve backend binary in product root: {e}"))?,
    };
    if !backend.is_file() || !root.is_dir() {
        return Err("Backend must be a file and root must be a directory".into());
    }
    Ok((backend, root))
}

pub fn package_root(executable: &Path) -> Option<&Path> {
    let name = executable.file_name()?.to_str()?;
    if name != format!("jarvis-workbench{}", std::env::consts::EXE_SUFFIX) {
        return None;
    }
    let parent = executable.parent()?;
    if parent.file_name()? == "build" {
        return parent.parent();
    }
    if parent.file_name()? != "MacOS" {
        return None;
    }
    let contents = parent.parent()?;
    let app = contents.parent()?;
    let build = app.parent()?;
    if contents.file_name()? == "Contents"
        && app.file_name()? == "JarvisWorkbench.app"
        && build.file_name()? == "build"
    {
        return build.parent();
    }
    None
}

fn load_durable_logs(binary: &Path) -> Result<DurableLogsSnapshot, String> {
    let mut child = Command::new(binary)
        .args(["logs", "--json", "--tail", "100"])
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| format!("Cannot run `jarvis logs`: {e}"))?;

    let mut stdout_bytes = Vec::new();
    if let Some(stdout) = child.stdout.take() {
        stdout
            .take(MAX_DURABLE_LOG_OUTPUT_BYTES as u64 + 1)
            .read_to_end(&mut stdout_bytes)
            .map_err(|e| format!("Failed reading durable logs output: {e}"))?;
    }
    let mut stderr_bytes = Vec::new();
    if let Some(stderr) = child.stderr.take() {
        stderr
            .take(16 * 1024)
            .read_to_end(&mut stderr_bytes)
            .map_err(|e| format!("Failed reading durable logs stderr: {e}"))?;
    }
    let status = child
        .wait()
        .map_err(|e| format!("Failed waiting for `jarvis logs`: {e}"))?;

    if stdout_bytes.len() > MAX_DURABLE_LOG_OUTPUT_BYTES {
        return Err("Durable logs output exceeded 2 MiB limit.".into());
    }
    if !status.success() {
        let stderr_text = redact_stderr_line(&String::from_utf8_lossy(&stderr_bytes));
        let detail = stderr_text.trim();
        return Err(if detail.is_empty() {
            format!("`jarvis logs` exited with status {status}.")
        } else {
            format!("`jarvis logs` failed: {detail}")
        });
    }
    let report: DurableLogsReport = serde_json::from_slice(&stdout_bytes)
        .map_err(|e| format!("Cannot parse `jarvis logs --json` output: {e}"))?;
    let mut lines = report.tail.map(|t| t.lines).unwrap_or_default();
    if lines.len() > MAX_LOG_DRAWER_LINES {
        let drain = lines.len() - MAX_LOG_DRAWER_LINES;
        lines.drain(..drain);
    }
    Ok(DurableLogsSnapshot {
        dir: report.dir,
        enabled: report.enabled,
        lines,
    })
}

fn run_status(run: &RunSnapshot) -> String {
    let phase = phase_label(&run.state.phase);
    if run.finished {
        format!(
            "{} · {}",
            if run.error.is_empty() {
                "Finished"
            } else {
                "Finished with error"
            },
            phase
        )
    } else {
        phase
    }
}

#[derive(Clone, Copy)]
enum BadgeTone {
    Ready,
    Error,
    Warning,
    Neutral,
}

fn status_badge(ui: &mut egui::Ui, text: &str, tone: BadgeTone) {
    let (fill, fg) = match tone {
        BadgeTone::Ready => (
            egui::Color32::from_rgb(220, 248, 224),
            egui::Color32::from_rgb(14, 116, 44),
        ),
        BadgeTone::Error => (
            egui::Color32::from_rgb(255, 218, 214),
            egui::Color32::from_rgb(147, 0, 10),
        ),
        BadgeTone::Warning => (
            egui::Color32::from_rgb(255, 241, 204),
            egui::Color32::from_rgb(128, 77, 0),
        ),
        BadgeTone::Neutral => (
            egui::Color32::from_rgb(225, 233, 247),
            egui::Color32::from_rgb(67, 70, 85),
        ),
    };
    egui::Frame::new()
        .fill(fill)
        .corner_radius(4.0)
        .inner_margin(egui::Margin::symmetric(8, 3))
        .show(ui, |ui| {
            ui.label(egui::RichText::new(text).color(fg).strong().small());
        });
}

fn technical_details_json(ui: &mut egui::Ui, id_salt: &str, value: &Value) {
    egui::CollapsingHeader::new("Technical details (JSON) · 128 KiB preview limit")
        .id_salt(id_salt)
        .default_open(false)
        .show(ui, |ui| {
            json_view(ui, value);
        });
}

fn partial_payload_fallback(ui: &mut egui::Ui, subject: &str, parse_error: Option<&str>) {
    ui.group(|ui| {
        ui.horizontal(|ui| {
            ui.strong(subject);
            status_badge(ui, "Partial summary", BadgeTone::Warning);
        });
        ui.label("The backend returned an unexpected payload shape. Expand Technical details (JSON) below to inspect the raw response.");
        if let Some(err) = parse_error {
            ui.small(format!("Decode detail: {err}"));
        }
    });
}

fn checklist_row(ui: &mut egui::Ui, title: &str, detail: &str, badge: &str, tone: BadgeTone) {
    ui.horizontal(|ui| {
        ui.vertical(|ui| {
            ui.strong(title);
            ui.small(detail);
        });
        ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
            status_badge(ui, badge, tone);
        });
    });
    ui.separator();
}

fn doctor_checklist_ui(ui: &mut egui::Ui, payload: Option<&Payload<DoctorReport>>) {
    let Some(payload) = payload else {
        ui.group(|ui| {
            ui.strong("Permissions & Environment");
            ui.label("Click Run doctor to verify OS permissions, local binaries, policy engine, and Gemini credential readiness.");
        });
        return;
    };
    if let Some(report) = &payload.parsed {
        ui.group(|ui| {
            ui.strong("Permissions & Environment");
            ui.separator();
            if !report.error.is_empty() {
                ui.colored_label(
                    egui::Color32::from_rgb(180, 40, 35),
                    format!("Broker probe error: {}", report.error),
                );
                ui.separator();
            }

            let screen_title = if report.platform == "darwin" || report.platform.is_empty() {
                "Screen Recording"
            } else {
                "Screen Capture"
            };
            let (screen_badge, screen_tone, screen_detail) = match &report.broker {
                Some(probe) => {
                    let check = probe.screen_recording_check(&report.platform);
                    match check.state {
                        PermissionState::Ready => ("Ready", BadgeTone::Ready, check.detail),
                        PermissionState::ActionRequired => {
                            ("Action Required", BadgeTone::Error, check.detail)
                        }
                        PermissionState::Unavailable => {
                            ("Unavailable", BadgeTone::Neutral, check.detail)
                        }
                    }
                }
                None => (
                    "Unavailable",
                    BadgeTone::Warning,
                    "Broker probe did not complete. Verify the broker binary and re-run doctor."
                        .into(),
                ),
            };
            checklist_row(ui, screen_title, &screen_detail, screen_badge, screen_tone);

            let (ax_badge, ax_tone, ax_detail) = match &report.broker {
                Some(probe) => {
                    let check = probe.accessibility_check();
                    match check.state {
                        PermissionState::Ready => ("Ready", BadgeTone::Ready, check.detail),
                        PermissionState::ActionRequired => {
                            ("Action Required", BadgeTone::Error, check.detail)
                        }
                        PermissionState::Unavailable => {
                            ("Unavailable", BadgeTone::Neutral, check.detail)
                        }
                    }
                }
                None => (
                    "Unavailable",
                    BadgeTone::Warning,
                    "Broker probe did not complete. Accessibility status is unknown.".into(),
                ),
            };
            checklist_row(ui, "Accessibility", &ax_detail, ax_badge, ax_tone);

            let required_bins = [
                ("broker", "Broker"),
                ("bank", "Bank"),
                ("verifier", "Verifier"),
            ];
            let mut present = Vec::new();
            let mut missing = Vec::new();
            for (key, label) in required_bins {
                if report.binaries.get(key).copied().unwrap_or(false) {
                    present.push(label);
                } else {
                    missing.push(label);
                }
            }
            let (bin_badge, bin_tone, bin_detail) = if missing.is_empty() {
                (
                    "Ready",
                    BadgeTone::Ready,
                    "Broker, Bank, and Verifier detected.".into(),
                )
            } else {
                (
                    "Blocked",
                    BadgeTone::Error,
                    format!(
                        "Missing: {}. Present: {}.",
                        missing.join(", "),
                        if present.is_empty() {
                            "none".into()
                        } else {
                            present.join(", ")
                        }
                    ),
                )
            };
            checklist_row(ui, "Local Binaries", &bin_detail, bin_badge, bin_tone);

            let (policy_badge, policy_tone, policy_detail) = match report.gusset.as_str() {
                "ok" => (
                    "Ready",
                    BadgeTone::Ready,
                    "Embedded Rust policy engine (gusset) passed self-test.".into(),
                ),
                "not_linked" => (
                    "Not Linked",
                    BadgeTone::Neutral,
                    "Standard build without embedded Rust policy engine.".into(),
                ),
                "" => (
                    "Unknown",
                    BadgeTone::Neutral,
                    "Policy engine status was not reported.".into(),
                ),
                other => (
                    "Blocked",
                    BadgeTone::Error,
                    format!("Policy engine self-test failed ({other})."),
                ),
            };
            checklist_row(
                ui,
                "Policy Engine",
                &policy_detail,
                policy_badge,
                policy_tone,
            );

            let (gemini_badge, gemini_tone, gemini_detail) = if report.gemini_configured {
                (
                    "Ready",
                    BadgeTone::Ready,
                    "Session credential is configured in backend memory.",
                )
            } else {
                (
                    "Not Configured",
                    BadgeTone::Neutral,
                    "Set a session key below to enable discovery.",
                )
            };
            checklist_row(
                ui,
                "Gemini Credential",
                gemini_detail,
                gemini_badge,
                gemini_tone,
            );

            let qual_badge = qualification_label(&report.qualification);
            let qual_tone = match report.qualification.as_str() {
                "passed" | "qualified" => BadgeTone::Ready,
                "failed" | "blocked" => BadgeTone::Error,
                _ => BadgeTone::Neutral,
            };
            let platform_text = platform_label(&report.platform, &report.architecture);
            ui.horizontal(|ui| {
                ui.vertical(|ui| {
                    ui.strong("Qualification");
                    ui.small(platform_text);
                });
                ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                    status_badge(ui, &qual_badge, qual_tone);
                });
            });
        });
    } else {
        partial_payload_fallback(ui, "Diagnostics report", payload.parse_error.as_deref());
    }
    technical_details_json(ui, "doctor-json", &payload.raw);
}

fn promotion_history_ui(ui: &mut egui::Ui, payload: Option<&Payload<PromotionHistory>>) {
    let Some(payload) = payload else {
        ui.label("Select a capability from the catalog to inspect its promotion history.");
        return;
    };
    if let Some(history) = &payload.parsed {
        if history.history.is_empty() {
            ui.label("No promotions recorded for this capability yet.");
        } else {
            egui::ScrollArea::horizontal()
                .id_salt("promotion-history-scroll")
                .show(ui, |ui| {
                    egui::Grid::new("promotion-history-table")
                        .striped(true)
                        .show(ui, |ui| {
                            for heading in ["Revision", "Promoted at", "Actor", "SHA-256"] {
                                ui.strong(heading);
                            }
                            ui.end_row();
                            for item in &history.history {
                                ui.label(&item.revision);
                                ui.label(if item.promoted_at.is_empty() {
                                    "—"
                                } else {
                                    item.promoted_at.as_str()
                                });
                                let actor = if item.promoted_by.is_empty() {
                                    "Operator".into()
                                } else {
                                    actor_label(&item.promoted_by)
                                };
                                ui.label(actor);
                                ui.monospace(short_sha(&item.sha256))
                                    .on_hover_text(&item.sha256);
                                ui.end_row();
                            }
                        });
                });
        }
    } else {
        partial_payload_fallback(ui, "Promotion history", payload.parse_error.as_deref());
    }
    technical_details_json(ui, "promotion-history-json", &payload.raw);
}

fn discovery_status_ui(ui: &mut egui::Ui, payload: Option<&Payload<DiscoveryStatus>>) {
    let Some(payload) = payload else {
        ui.label("No discovery session started yet.");
        return;
    };
    if let Some(status) = &payload.parsed {
        ui.group(|ui| {
            ui.horizontal(|ui| {
                ui.strong("Discovery status");
                let phase = phase_label(&status.state.phase);
                let tone = if !status.error.is_empty() || status.state.phase == "failed" {
                    BadgeTone::Error
                } else if status.finished && status.state.phase == "completed" {
                    BadgeTone::Ready
                } else if status.finished {
                    BadgeTone::Warning
                } else {
                    BadgeTone::Neutral
                };
                status_badge(ui, &phase, tone);
                if status.finished {
                    status_badge(
                        ui,
                        if status.error.is_empty() {
                            "Finished"
                        } else {
                            "Finished with error"
                        },
                        if status.error.is_empty() {
                            BadgeTone::Ready
                        } else {
                            BadgeTone::Error
                        },
                    );
                } else {
                    status_badge(ui, "In progress", BadgeTone::Neutral);
                }
            });
            if !status.run_id.is_empty() {
                ui.small(format!(
                    "Run {} · epoch {} · step {}",
                    status.run_id, status.state.epoch, status.state.step_index
                ));
            }
            if !status.error.is_empty() {
                ui.colored_label(egui::Color32::from_rgb(180, 40, 35), &status.error);
            }
            if !status.state.reason.is_empty() {
                ui.label(&status.state.reason);
            }
            if let Some(cap) = &status.capability
                && !cap.id.is_empty()
            {
                ui.separator();
                ui.strong(format!(
                    "Published capability: {} / {}",
                    cap.id, cap.revision
                ));
                if !cap.description.is_empty() {
                    ui.label(&cap.description);
                }
            }
        });
    } else {
        partial_payload_fallback(ui, "Discovery status", payload.parse_error.as_deref());
    }
    technical_details_json(ui, "discovery-status-json", &payload.raw);
}

fn evidence_report_ui(ui: &mut egui::Ui, payload: Option<&Payload<EvidenceReport>>) {
    let Some(payload) = payload else {
        ui.label("Finish a run and verify recorded evidence to inspect its acceptance report.");
        return;
    };
    if let Some(report) = &payload.parsed {
        ui.group(|ui| {
            let verdict_text = verdict_label(&report.verdict);
            let tone = match report.verdict.as_str() {
                "passed" => BadgeTone::Ready,
                "failed" => BadgeTone::Error,
                "incomplete" => BadgeTone::Warning,
                _ => BadgeTone::Neutral,
            };
            ui.horizontal(|ui| {
                ui.strong("Acceptance verdict");
                status_badge(ui, &verdict_text, tone);
            });
            if !report.run_id.is_empty() {
                ui.small(format!(
                    "Run {} · Contract {} · Bundle {}",
                    report.run_id,
                    short_sha(&report.contract_sha256),
                    short_sha(&report.bundle_sha256)
                ));
            }
            if !report.issues.is_empty() {
                ui.separator();
                ui.strong("Issues");
                for issue in &report.issues {
                    ui.horizontal(|ui| {
                        status_badge(ui, &verdict_label(&issue.verdict), BadgeTone::Error);
                        ui.label(&issue.code);
                    });
                }
            }
            if !report.criteria.is_empty() {
                ui.separator();
                ui.strong("Criteria");
                egui::ScrollArea::horizontal()
                    .id_salt("evidence-criteria-scroll")
                    .show(ui, |ui| {
                        egui::Grid::new("evidence-criteria-table")
                            .striped(true)
                            .show(ui, |ui| {
                                for heading in ["Criterion", "Required", "Verdict", "Reason"] {
                                    ui.strong(heading);
                                }
                                ui.end_row();
                                for criterion in &report.criteria {
                                    ui.label(&criterion.id);
                                    ui.label(if criterion.required { "Yes" } else { "No" });
                                    let c_tone = match criterion.verdict.as_str() {
                                        "passed" => BadgeTone::Ready,
                                        "failed" => BadgeTone::Error,
                                        "incomplete" => BadgeTone::Warning,
                                        _ => BadgeTone::Neutral,
                                    };
                                    status_badge(ui, &verdict_label(&criterion.verdict), c_tone);
                                    ui.label(if criterion.reason.is_empty() {
                                        "—"
                                    } else {
                                        criterion.reason.as_str()
                                    });
                                    ui.end_row();
                                }
                            });
                    });
            }
        });
    } else {
        partial_payload_fallback(ui, "Acceptance evidence", payload.parse_error.as_deref());
    }
    technical_details_json(ui, "evidence-report-json", &payload.raw);
}

fn state_summary_rows(ui: &mut egui::Ui, label: &str, state: &State) {
    ui.strong(label);
    ui.small(format!(
        "Phase: {} · Epoch: {} · Event: {} · Step: {}",
        phase_label(&state.phase),
        state.epoch,
        state.sequence,
        state.step_index
    ));
    if !state.reason.is_empty() {
        ui.label(format!("Reason: {}", state.reason));
    }
    if let Some(outputs) = &state.outputs
        && !outputs.is_empty()
    {
        for (k, v) in outputs {
            ui.label(format!("{k}: {}", typed_value_summary(v)));
        }
    }
}

fn trace_summary_ui(
    ui: &mut egui::Ui,
    journal: Option<&Payload<TraceJournal>>,
    replay: Option<&Payload<TraceReplay>>,
    selected_step: &mut Option<usize>,
    filter_kind: &mut String,
    filter_query: &mut String,
    offline_timeline: &mut OfflineTraceViewModel,
) {
    if journal.is_none() && replay.is_none() {
        offline_timeline.clear();
        ui.label("Load an offline trace or replay it against a compiled capability to compare reconstructed state.");
        return;
    }
    let replay_data = replay.and_then(|p| p.parsed.as_ref());
    let replay_steps = replay_data
        .map(|r| r.steps.as_slice())
        .filter(|steps| !steps.is_empty());
    if replay_data.is_some_and(|r| r.steps_truncated) {
        ui.label("This trace is too large for stepped replay; showing the recorded events without per-step state.");
    }
    let journal_events = journal
        .and_then(|p| p.parsed.as_ref())
        .map(|j| j.events.as_slice())
        .filter(|events| !events.is_empty());

    offline_timeline.sync_payload(journal, replay);

    if offline_timeline.has_events() {
        ui.group(|ui| {
            ui.strong("Offline trace timeline");
            ui.horizontal_wrapped(|ui| {
                editable_text(
                    ui,
                    "Search",
                    "offline-trace-query",
                    filter_query,
                    128,
                    false,
                );
                if facet_combo_box(
                    ui,
                    "offline-trace-kind",
                    "Kind",
                    filter_kind,
                    &offline_timeline.facets().kinds,
                ) {
                    *selected_step = None;
                }
                if (!filter_kind.is_empty() || !filter_query.is_empty())
                    && ui.button("Clear trace filters").clicked()
                {
                    filter_kind.clear();
                    filter_query.clear();
                    *selected_step = None;
                }
            });

            offline_timeline.sync_filters(filter_kind, filter_query);

            let stepper = TimelineStepper {
                id_salt: "offline-trace-timeline",
                max_height: 220.0,
                empty_message: "No offline trace events match the active filters.",
                keyboard_enabled: true,
            };
            stepper.show(ui, offline_timeline.row_labels(), selected_step);

            if let Some(visible_pos) = *selected_step
                && let Some(orig_idx) = offline_timeline.original_index(visible_pos)
            {
                ui.separator();
                if let Some(step) = replay_steps.and_then(|steps| steps.get(orig_idx)) {
                    let ev_kind = step
                        .event
                        .get("kind")
                        .and_then(Value::as_str)
                        .unwrap_or("event");
                    ui.strong(format!(
                        "Step {} · {}",
                        step.index + 1,
                        humanize_token(ev_kind)
                    ));
                    let before = replay_data
                        .and_then(|r| r.step_before(orig_idx))
                        .cloned()
                        .unwrap_or_default();
                    state_diff_ui(ui, "offline-trace-step-diff", &before, &step.after);
                    technical_details_json(ui, "offline-trace-step-event-json", &step.event);
                } else if let Some(ev) = journal_events.and_then(|events| events.get(orig_idx)) {
                    let ev_kind = ev.get("kind").and_then(Value::as_str).unwrap_or("event");
                    ui.strong(format!("Event {} · {}", orig_idx + 1, humanize_token(ev_kind)));
                    ui.small("Replay this trace against a compiled capability to inspect per-step reconstructed state diffs.");
                    technical_details_json(ui, "offline-trace-event-json", ev);
                }
            }
        });
    }
    if let Some(payload) = journal {
        if let Some(data) = &payload.parsed {
            ui.group(|ui| {
                ui.horizontal(|ui| {
                    ui.strong("Recorded offline trace");
                    status_badge(
                        ui,
                        &phase_label(&data.state.phase),
                        if data.error.is_empty() && data.state.phase == "completed" {
                            BadgeTone::Ready
                        } else if !data.error.is_empty() {
                            BadgeTone::Error
                        } else {
                            BadgeTone::Neutral
                        },
                    );
                });
                ui.small(format!("{} recorded event(s)", data.events.len()));
                if !data.error.is_empty() {
                    ui.colored_label(egui::Color32::from_rgb(180, 40, 35), &data.error);
                }
                state_summary_rows(ui, "Initial state", &data.initial);
                ui.separator();
                state_summary_rows(ui, "Recorded final state", &data.state);
            });
        } else {
            partial_payload_fallback(ui, "Offline trace", payload.parse_error.as_deref());
        }
        technical_details_json(ui, "trace-journal-json", &payload.raw);
    }
    if let Some(payload) = replay {
        if let Some(data) = &payload.parsed {
            ui.group(|ui| {
                ui.horizontal(|ui| {
                    ui.strong("Offline replay result");
                    status_badge(
                        ui,
                        &phase_label(&data.state.phase),
                        if data.state.phase == "completed" {
                            BadgeTone::Ready
                        } else {
                            BadgeTone::Neutral
                        },
                    );
                });
                state_summary_rows(ui, "Reconstructed final state", &data.state);
                if let Some(recorded) = journal.and_then(|j| j.parsed.as_ref()) {
                    ui.separator();
                    ui.strong("Replay state comparison");
                    egui::Grid::new("replay-comparison-table")
                        .striped(true)
                        .show(ui, |ui| {
                            for heading in ["Field", "Recorded", "Replayed", "Match"] {
                                ui.strong(heading);
                            }
                            ui.end_row();
                            let rows = [
                                (
                                    "Phase",
                                    phase_label(&recorded.state.phase),
                                    phase_label(&data.state.phase),
                                    recorded.state.phase == data.state.phase,
                                ),
                                (
                                    "Epoch",
                                    recorded.state.epoch.to_string(),
                                    data.state.epoch.to_string(),
                                    recorded.state.epoch == data.state.epoch,
                                ),
                                (
                                    "Event sequence",
                                    recorded.state.sequence.to_string(),
                                    data.state.sequence.to_string(),
                                    recorded.state.sequence == data.state.sequence,
                                ),
                                (
                                    "Step index",
                                    recorded.state.step_index.to_string(),
                                    data.state.step_index.to_string(),
                                    recorded.state.step_index == data.state.step_index,
                                ),
                            ];
                            for (field, rec, rep, matched) in rows {
                                ui.label(field);
                                ui.label(rec);
                                ui.label(rep);
                                status_badge(
                                    ui,
                                    if matched { "Match" } else { "Differs" },
                                    if matched {
                                        BadgeTone::Ready
                                    } else {
                                        BadgeTone::Error
                                    },
                                );
                                ui.end_row();
                            }
                        });
                }
            });
        } else {
            partial_payload_fallback(ui, "Offline replay", payload.parse_error.as_deref());
        }
        technical_details_json(ui, "trace-replay-json", &payload.raw);
    }
}

fn reconciliation_ui(ui: &mut egui::Ui, reconciliation: &Reconciliation) {
    ui.group(|ui| {
        ui.horizontal(|ui| {
            ui.strong("Reconciliation summary");
            status_badge(
                ui,
                &verdict_label(&reconciliation.status),
                if reconciliation.status == "observed" {
                    BadgeTone::Warning
                } else {
                    BadgeTone::Error
                },
            );
            status_badge(
                ui,
                &format!("Acceptance: {}", verdict_label(&reconciliation.acceptance)),
                BadgeTone::Error,
            );
        });
        ui.small(format!(
            "Action {} · Epoch {} · Observation {}",
            reconciliation.action_id,
            reconciliation.epoch,
            if reconciliation.observation_id.is_empty() {
                "—"
            } else {
                reconciliation.observation_id.as_str()
            }
        ));
        if !reconciliation.reason.is_empty() {
            ui.label(&reconciliation.reason);
        }
        if !reconciliation.observed_facts.is_empty() {
            ui.separator();
            egui::Grid::new("reconciliation-facts")
                .striped(true)
                .show(ui, |ui| {
                    ui.strong("Observed fact");
                    ui.strong("Value");
                    ui.end_row();
                    for (key, value) in &reconciliation.observed_facts {
                        ui.label(key);
                        ui.label(typed_value_summary(value));
                        ui.end_row();
                    }
                });
        }
    });
    if let Ok(value) = serde_json::to_value(reconciliation) {
        technical_details_json(ui, "reconciliation-json", &value);
    }
}

fn typed_outputs_ui(ui: &mut egui::Ui, outputs: &BTreeMap<String, Value>) {
    if outputs.is_empty() {
        ui.label("No outputs recorded.");
        return;
    }
    egui::Grid::new("typed-outputs-table")
        .striped(true)
        .show(ui, |ui| {
            ui.strong("Output");
            ui.strong("Value");
            ui.end_row();
            for (name, value) in outputs {
                ui.label(name);
                ui.label(typed_value_summary(value));
                ui.end_row();
            }
        });
    if let Ok(value) = serde_json::to_value(outputs) {
        technical_details_json(ui, "typed-outputs-json", &value);
    }
}

fn selector_summary_ui(ui: &mut egui::Ui, selector: &Value, id_salt: &str) {
    if let Some(obj) = selector.as_object() {
        let mut details = Vec::new();
        for (key, label) in [
            ("role", "Role"),
            ("name", "Name"),
            ("identifier", "Identifier"),
            ("ancestor", "Ancestor"),
            ("stability", "Stability"),
        ] {
            if let Some(val) = obj.get(key).and_then(Value::as_str)
                && !val.is_empty()
            {
                details.push(format!("{label}: {val}"));
            }
        }
        if let Some(visual) = obj.get("visual").and_then(Value::as_object) {
            if let Some(sha) = visual.get("sha256").and_then(Value::as_str) {
                details.push(format!("Template: {}", short_sha(sha)));
            }
            if let (Some(w), Some(h)) = (
                visual.get("width").and_then(Value::as_u64),
                visual.get("height").and_then(Value::as_u64),
            ) {
                details.push(format!("Size: {w}×{h} px"));
            }
        }
        if !details.is_empty() {
            ui.label(details.join(" · "));
        }
    }
    technical_details_json(ui, id_salt, selector);
}

fn visual_match_summary_ui(ui: &mut egui::Ui, visual: &VisualMatch) {
    ui.group(|ui| {
        ui.strong(format!("Target {}", visual.target_id));
        ui.small(format!(
            "Matched crop x={} y={} {}×{} px · Template {} · Frame {}",
            visual.matched.x,
            visual.matched.y,
            visual.matched.width,
            visual.matched.height,
            short_sha(&visual.anchor_sha256),
            short_sha(&visual.frame_sha256)
        ));
    });
    if let Ok(value) = serde_json::to_value(visual) {
        technical_details_json(ui, "visual-match-json", &value);
    }
}

fn selected_record_summary_ui(ui: &mut egui::Ui, record: &Record) {
    ui.group(|ui| {
        ui.horizontal(|ui| {
            ui.strong(record_kind_label(&record.kind));
            let stage = record_stage_label(&record.stage);
            if !stage.is_empty() {
                status_badge(ui, &stage, BadgeTone::Neutral);
            }
            status_badge(ui, &actor_label(&record.actor), BadgeTone::Neutral);
        });
        ui.small(format!(
            "Epoch {} · Action {}",
            record.epoch,
            if record.action_id.is_empty() {
                "—"
            } else {
                record.action_id.as_str()
            }
        ));
        if !record.reason.is_empty() {
            ui.colored_label(
                egui::Color32::from_rgb(180, 40, 35),
                format!("Refusal / reason: {}", record.reason),
            );
        }
        if let Some(obs) = &record.observation {
            ui.small(format!(
                "Observation {} · Window: {} · {}",
                obs.observation_id,
                obs.window.title,
                if obs.complete {
                    "Complete"
                } else {
                    "Incomplete"
                }
            ));
        }
    });
    if let Ok(value) = serde_json::to_value(record) {
        technical_details_json(ui, "selected-record-json", &value);
    }
}

fn strip_observation_screenshot(value: &mut Value) {
    if let Some(shot) = value
        .get_mut("observation")
        .and_then(Value::as_object_mut)
        .and_then(|obs| obs.get_mut("screenshot"))
        .and_then(Value::as_object_mut)
    {
        shot.remove("base64");
    }
}

fn decode<T: serde::de::DeserializeOwned>(value: Value) -> Result<T, String> {
    serde_json::from_value(value).map_err(|error| format!("Backend schema mismatch: {error}"))
}
fn json_view(ui: &mut egui::Ui, value: &Value) {
    if value.is_null() {
        ui.label("No result loaded.");
        return;
    }
    struct Preview(Vec<u8>);
    impl std::io::Write for Preview {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            if self.0.len() + bytes.len() > 128 * 1024 {
                return Err(std::io::Error::other("preview limit"));
            }
            self.0.extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let mut preview = Preview(Vec::new());
    let truncated = serde_json::to_writer_pretty(&mut preview, value).is_err();
    ui.monospace(String::from_utf8_lossy(&preview.0));
    if truncated {
        ui.label("JSON preview stopped at 128 KiB. Export the evidence for the complete data.");
    }
}

impl eframe::App for Workbench {
    fn ui(&mut self, ui: &mut egui::Ui, _frame: &mut eframe::Frame) {
        self.draw(ui);
    }
}

#[cfg(test)]
mod tests {
    use super::{
        AsyncResult, BackendLifecycle, EditorMode, InterruptedRun, LogSource, Pending,
        TIMELINE_PAGE_SIZE, Tab, TimelineFilter, Workbench,
    };
    use crate::editor::Document;
    use crate::model::{Capability, Entry, Input, Observation, Parameter, Payload, RunSnapshot};
    use crate::picker::{hit_test_pixel, parent_ancestor_name};
    use crate::transport::{ApiError, Backend, Message, Response};
    use eframe::egui::{self, accesskit::Role};
    use egui_kittest::{
        Harness,
        kittest::{NodeT, Queryable},
    };
    use serde_json::{Value, json};
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::sync::mpsc::{Receiver, SyncSender};
    use std::time::{Duration, Instant};

    fn mark_connecting(app: &mut Workbench) {
        let current = std::mem::replace(
            &mut app.lifecycle,
            BackendLifecycle::Unconfigured {
                reason: String::new(),
            },
        );
        app.lifecycle = match current {
            BackendLifecycle::Connected { backend } => BackendLifecycle::Connecting { backend },
            other => other,
        };
    }

    fn app() -> (Workbench, Receiver<Vec<u8>>, SyncSender<Message>) {
        let (backend, input, output) = Backend::test_pair();
        let mut app = Workbench::new(
            backend,
            PathBuf::from("unused-test-backend"),
            PathBuf::from("/test-root"),
        );
        let hello: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(hello["op"], "hello");
        assert_eq!(hello["params"]["protocol"], 1);
        app.pending.clear();
        let current = std::mem::replace(
            &mut app.lifecycle,
            BackendLifecycle::Unconfigured {
                reason: String::new(),
            },
        );
        app.lifecycle = match current {
            BackendLifecycle::Connecting { backend } => BackendLifecycle::Connected { backend },
            other => other,
        };
        app.snapshot_valid = true;
        app.ops = [
            "jarvis.run.control",
            "jarvis.run.get",
            "jarvis.capability.compile",
            "jarvis.key.set",
            "jarvis.trace.load",
            "jarvis.run.assist",
            "jarvis.run.assist.cancel",
            "jarvis.job.get",
            "jarvis.inputs.profiles",
            "jarvis.inputs.list-keys",
            "jarvis.inputs.put",
            "jarvis.inputs.delete",
        ]
        .into_iter()
        .map(String::from)
        .collect();
        app.next_poll = Instant::now() + Duration::from_secs(600);
        (app, input, output)
    }

    fn snapshot() -> RunSnapshot {
        serde_json::from_value(json!({
            "run_id":"run-1", "state": {"run_id":"run-1","session_id":"desktop-1","epoch":3,"sequence":14,
                "phase":"awaiting_approval","capability_sha256":"abc","step_index":0,
                "observation":{"id":"obs-14","target_id":"node-7","matches":1,"complete":true,"actionable":true}},
            "finished":false,"pending_action_id":"run-1:confirm","records":[]
        })).unwrap()
    }

    fn visual_snapshot() -> RunSnapshot {
        let anchor = json!({"png_base64":"test-only-unrendered","sha256":"a".repeat(64),"width":8,"height":8,"frame_width":32,"frame_height":32,"window_width":32.0,"window_height":32.0,"scale":1.0,"search":{"x":0,"y":0,"width":16,"height":16},"click":{"x":4,"y":4}});
        serde_json::from_value(json!({"run_id":"run-1","state":{"run_id":"run-1","session_id":"desktop-1","epoch":3,"sequence":14,"phase":"awaiting_approval","step_index":0,"observation":{"id":"obs-14","target_id":"visual-1","matches":1,"complete":true,"actionable":true,"visual":{"target_id":"visual-1","anchor_sha256":"a".repeat(64),"frame_sha256":"b".repeat(64),"matched":{"x":4,"y":4,"width":8,"height":8},"screen_bounds":{"x":4.0,"y":4.0,"width":8.0,"height":8.0}}}},"finished":false,"pending_action_id":"run-1:click","records":[],"capability":{"schema_version":1,"id":"visual","revision":"1","description":"","parameters":null,"steps":[{"id":"click","kind":"click","effect":"change","target":"icon"}],"targets":{"icon":{"visual":anchor}}},"observation":{"observation_id":"obs-14","epoch":3,"complete":true,"window":{"pid":1,"window_id":2,"title":"Bank","foreground":true},"nodes":[],"screenshot":{"mime_type":"image/png","base64":"","width":32,"height":32}}})).unwrap()
    }

    fn harness(app: Workbench) -> Harness<'static, Workbench> {
        Harness::builder()
            .with_size(egui::vec2(1280.0, 900.0))
            // egui_kittest 0.38 panics on glyphs the bundled fonts lack (e.g. the arrows in
            // some labels); the app itself renders tofu there, as these tests always did.
            .allow_missing_glyphs()
            .build_ui_state(|ui, app| app.draw(ui), app)
    }

    fn pending(op: &str, subject: &str) -> Pending {
        Pending {
            op: op.into(),
            subject: subject.into(),
            sent: Instant::now(),
            source: None,
            cursor: 0,
            paged: false,
            offset: 0,
            run_binding: None,
        }
    }

    #[test]
    fn structured_revision_edit_invalidates_compilation_without_dispatch() {
        let (mut app, input, _output) = app();
        let source = include_str!("../../../../examples/balance.json");
        app.tab = Tab::Editor;
        app.session.source = source.into();
        app.compiled_source = source.into();
        app.capability_path = "balance.json".into();
        app.compiled_path = app.capability_path.clone();
        app.digest = "old-compiled-digest".into();
        app.notice = "Compiled revision · old-compiled-digest".into();
        app.capability = Some(serde_json::from_str(source).unwrap());
        app.session.editor = Some(crate::editor::Document::from_compiled_source(source).unwrap());
        assert!(app.current_compilation());
        let mut harness = harness(app);
        harness.run_steps(3);
        assert!(
            harness.state().current_compilation(),
            "merely rendering forms must preserve compiled bytes"
        );
        let (target_node, target_tree) = harness
            .get_by_role_and_label(Role::TextInput, "Revision")
            .accesskit_node()
            .locate();
        harness.event(egui::Event::AccessKitActionRequest(
            egui::accesskit::ActionRequest {
                action: egui::accesskit::Action::SetValue,
                target_node,
                target_tree,
                data: Some(egui::accesskit::ActionData::Value("2".into())),
            },
        ));
        harness.run_steps(3);
        let edited: Value = serde_json::from_str(&harness.state().session.source).unwrap();
        assert_eq!(edited["revision"], "2");
        assert_eq!(edited["steps"][0]["input"]["key"], "member_id");
        assert!(!harness.state().current_compilation());
        assert_eq!(
            harness.state().notice,
            "Capability source changed. Compile before invoking or promoting."
        );
        assert!(
            input.try_recv().is_err(),
            "form editing cannot compile, invoke or approve implicitly"
        );
        let params = json!({"source":harness.state().session.source,"register":false});
        harness
            .state_mut()
            .request("jarvis.capability.compile", params, "");
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.capability.compile");
        assert_eq!(
            serde_json::from_str::<Value>(request["params"]["source"].as_str().unwrap()).unwrap()["revision"],
            "2"
        );
    }

    #[test]
    fn anchor_creation_cannot_replace_a_changed_editor() {
        let (mut app, _input, _output) = app();
        app.session.source = "changed".into();
        let mut request = pending("jarvis.anchor.create", "visual");
        request.source = Some("original".into());
        request.run_binding = Some(app.run_id.clone());
        let error = app
            .apply_result(&request, json!({"visual":{}}))
            .unwrap_err();
        assert!(error.contains("editor changed"));
        assert_eq!(app.session.source, "changed");
        assert!(app.session.editor.is_none());
    }

    #[test]
    fn session_switch_clears_approval_and_discards_previous_run_response() {
        let (mut app, input, _output) = app();
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.control_pending = Some((3, 14, "obs-14".into()));
        app.pending
            .insert("old-snapshot".into(), pending("jarvis.run.get", "run-1"));
        app.select_run("run-2".into());
        assert!(!app.snapshot_valid);
        assert!(app.control_pending.is_none());
        assert!(app.run.is_none());
        app.reply(
            &egui::Context::default(),
            Response {
                id: "old-snapshot".into(),
                ok: true,
                result: Some(json!({"run_id":"run-1"})),
                error: None,
            },
            None,
            None,
        );
        assert!(app.run.is_none());
        assert_eq!(app.run_id, "run-2");
        assert!(app.error.is_empty());
        assert!(
            input.try_recv().is_err(),
            "selecting a summary does not approve any action"
        );
    }

    #[test]
    fn historical_frame_keeps_original_run_binding_even_if_observation_ids_repeat() {
        let (mut app, _input, _output) = app();
        app.run_id = "new-run".into();
        let mut request = pending("jarvis.frame.get", "shared-observation-id");
        request.run_binding = Some("old-run".into());
        let error = app
            .apply_result(&request, json!({"observation":{}}))
            .unwrap_err();
        assert!(error.contains("old session's frame"));
        assert!(app.displayed_observation.is_none());
    }

    #[test]
    fn registry_summary_is_bounded_and_cannot_supply_an_approval() {
        let (mut app, input, _output) = app();
        let summary = json!({"run_id":"run-2","started_at":"2026-09-09T00:00:00Z","state":{"session_id":"desktop-2","epoch":3,"phase":"awaiting_approval"},"finished":false,"evidence_dir":"evidence/run-2"});
        app.apply_result(
            &pending("jarvis.run.list", ""),
            json!({"runs":[summary],"total_runs":1,"truncated":false,"desktop_owner":"run-2"}),
        )
        .unwrap();
        assert_eq!(app.run_list.desktop_owner, "run-2");
        assert!(app.run.is_none());
        assert!(input.try_recv().is_err());
        assert!(
            app.apply_result(
                &pending("jarvis.run.list", ""),
                json!({"runs":[summary,summary],"total_runs":2,"truncated":false})
            )
            .is_err()
        );
        assert_eq!(app.run_list.runs.len(), 1);
        let oversized: Vec<_> = (0..513)
            .map(|index| {
                let mut row = summary.clone();
                row["run_id"] = json!(format!("run-{index}"));
                row
            })
            .collect();
        assert!(
            app.apply_result(
                &pending("jarvis.run.list", ""),
                json!({"runs":oversized,"total_runs":513,"truncated":false})
            )
            .is_err()
        );
        assert_eq!(app.run_list.runs.len(), 1);
    }

    #[test]
    fn discovery_program_generation_allows_only_explicit_new_program_sequence_reset() {
        let (mut app, _input, _output) = app();
        app.run_id = "run-1".into();
        let mut previous = snapshot();
        previous.program_generation = 1;
        app.run = Some(previous);
        let same = json!({"run_id":"run-1","program_generation":1,"state":{"run_id":"run-1","session_id":"desktop-1","epoch":3,"sequence":1,"phase":"observing"},"finished":false,"records":[],"total_records":0});
        assert!(
            app.apply_result(&pending("jarvis.run.get", "run-1"), same.clone())
                .is_err()
        );
        let mut next = same;
        next["program_generation"] = json!(2);
        app.apply_result(&pending("jarvis.run.get", "run-1"), next.clone())
            .unwrap();
        assert_eq!(app.run.as_ref().unwrap().state.sequence, 1);
        next["program_generation"] = json!(3);
        next["state"]["epoch"] = json!(2);
        assert!(
            app.apply_result(&pending("jarvis.run.get", "run-1"), next)
                .is_err()
        );
        assert_eq!(app.run.as_ref().unwrap().program_generation, 2);
    }

    #[test]
    fn reconciliation_capture_never_enables_terminal_run_recovery() {
        let (mut app, input, _output) = app();
        app.run_id = "unknown-run".into();
        let value = json!({"run_id":"unknown-run","state":{"run_id":"unknown-run","session_id":"desktop-1","epoch":4,"sequence":15,"phase":"outcome_unknown"},"finished":true,"total_records":0,"records":[],"reconciliation":{"status":"observed","run_id":"unknown-run","session_id":"desktop-1","epoch":4,"action_id":"confirm","observation_id":"final-capture","reason":"Read-only observation after uncertain receipt","observed_facts":{"status":"Subaccount created"},"acceptance":"incomplete"}});
        app.apply_result(&pending("jarvis.run.get", "unknown-run"), value)
            .unwrap();
        let run = app.run.as_ref().unwrap();
        assert_eq!(run.state.phase, "outcome_unknown");
        assert!(run.control("resume").is_err());
        assert!(run.approval("approve").is_err());
        assert_eq!(
            run.reconciliation.as_ref().unwrap().acceptance,
            "incomplete"
        );
        assert!(input.try_recv().is_err());
    }

    #[test]
    fn approval_drawer_opens_from_editor_fetches_fresh_snapshot_and_preserves_unsaved_edits() {
        let (mut app, input, output) = app();
        let source = include_str!("../../../../examples/balance.json");
        app.tab = Tab::Editor;
        app.session.source =
            source.replace("\"revision\": \"1\"", "\"revision\": \"unsaved-draft\"");
        app.compiled_source = source.into();
        app.capability_path = "balance.json".into();
        app.compiled_path = app.capability_path.clone();
        app.digest = "old-digest".into();
        app.session.editor =
            Some(crate::editor::Document::from_compiled_source(&app.session.source).unwrap());
        let unsaved_source = app.session.source.clone();

        // Populate run_list with an awaiting approval run and stale control_pending
        app.control_pending = Some((1, 2, "stale-obs".into()));
        let summary = json!({
            "run_id": "run-2",
            "started_at": "2026-09-09T00:00:00Z",
            "state": {"run_id": "run-2", "session_id": "desktop-2", "epoch": 4, "phase": "awaiting_approval"},
            "finished": false,
            "evidence_dir": "evidence/run-2"
        });
        app.apply_result(
            &pending("jarvis.run.list", ""),
            json!({"runs": [summary], "total_runs": 1, "truncated": false, "desktop_owner": "run-2"}),
        )
        .unwrap();

        let mut harness = harness(app);
        harness.run_steps(3);
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Approvals pending (1)")
                .is_some(),
            "top bar must display clickable approval pill with count"
        );
        harness
            .get_by_role_and_label(Role::Button, "Approvals pending (1)")
            .click();
        harness.run_steps(3);

        // Must stay on Editor, clear stale controls, invalidate snapshot, and request jarvis.run.get
        assert_eq!(harness.state().tab as u8, Tab::Editor as u8);
        assert!(harness.state().approval_drawer_open);
        assert_eq!(harness.state().run_id, "run-2");
        assert!(!harness.state().snapshot_valid);
        assert!(harness.state().control_pending.is_none());
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Approve this action")
                .is_none(),
            "Approve must not be enabled before a fresh jarvis.run.get arrives"
        );

        let get_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(get_req["op"], "jarvis.run.get");
        assert_eq!(get_req["params"]["run_id"], "run-2");

        // Deliver fresh bound snapshot
        let fresh = json!({
            "run_id": "run-2",
            "state": {
                "run_id": "run-2",
                "session_id": "desktop-2",
                "epoch": 4,
                "sequence": 9,
                "phase": "awaiting_approval",
                "capability_sha256": "abc",
                "step_index": 0,
                "observation": {
                    "id": "obs-9",
                    "target_id": "node-submit",
                    "matches": 1,
                    "complete": true,
                    "actionable": true
                }
            },
            "finished": false,
            "pending_action_id": "run-2:submit",
            "records": [],
            "total_records": 0,
            "capability": {
                "schema_version": 1,
                "id": "transfer",
                "revision": "1",
                "description": "",
                "parameters": [],
                "steps": [{"id": "s1", "kind": "click", "target": "submit_transfer", "effect": "change"}],
                "targets": {}
            },
            "observation": {
                "observation_id": "obs-9",
                "epoch": 4,
                "complete": true,
                "window": {"pid": 10, "window_id": 20, "title": "North Member Bank", "foreground": true},
                "nodes": [{"id": "n1", "role": "text_field", "name": "Member ID", "value": "M-1001", "enabled": true, "editable": true}],
                "screenshot": {"mime_type": "image/png", "base64": "", "width": 32, "height": 32}
            }
        });
        output
            .send(Message::Reply {
                response: Response {
                    id: get_req["id"].as_str().unwrap().into(),
                    ok: true,
                    result: Some(fresh),
                    error: None,
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);

        assert!(harness.state().snapshot_valid);
        assert!(harness.query_by_label("click → submit_transfer").is_some());
        assert!(
            harness
                .query_by_label("Current window: North Member Bank")
                .is_some()
        );
        assert!(harness.query_by_label("Member ID: M-1001").is_some());

        harness
            .get_by_role_and_label(Role::Button, "Approve this action")
            .click();
        harness.run_steps(3);

        let control_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(control_req["op"], "jarvis.run.control");
        assert_eq!(control_req["params"]["run_id"], "run-2");
        assert_eq!(control_req["params"]["control"]["kind"], "approve");
        assert_eq!(
            control_req["params"]["control"]["action_id"],
            "run-2:submit"
        );
        assert_eq!(control_req["params"]["control"]["observation_id"], "obs-9");
        assert_eq!(control_req["params"]["control"]["epoch"], 4);

        // Close drawer and confirm unsaved editor state and active tab are preserved
        harness.get_by_role_and_label(Role::Button, "Close").click();
        harness.run_steps(3);
        assert!(!harness.state().approval_drawer_open);
        assert_eq!(harness.state().tab as u8, Tab::Editor as u8);
        assert_eq!(harness.state().session.source, unsaved_source);
    }

    #[test]
    fn approval_drawer_denies_from_catalog_and_switches_runs_safely() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Catalog;
        app.approval_drawer_open = true;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.apply_result(
            &pending("jarvis.run.list", ""),
            json!({
                "runs": [
                    {
                        "run_id": "run-1",
                        "started_at": "2026-09-09T00:00:00Z",
                        "state": {"run_id": "run-1", "session_id": "desktop-1", "epoch": 3, "phase": "awaiting_approval"},
                        "finished": false,
                        "evidence_dir": "evidence/run-1"
                    },
                    {
                        "run_id": "run-2",
                        "started_at": "2026-09-09T00:01:00Z",
                        "state": {"run_id": "run-2", "session_id": "desktop-2", "epoch": 5, "phase": "awaiting_approval"},
                        "finished": false,
                        "evidence_dir": "evidence/run-2"
                    }
                ],
                "total_runs": 2,
                "truncated": false,
                "desktop_owner": "run-1"
            }),
        )
        .unwrap();

        let mut harness = harness(app);
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Deny this action")
            .click();
        harness.run_steps(3);
        let deny_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(deny_req["op"], "jarvis.run.control");
        assert_eq!(deny_req["params"]["control"]["kind"], "deny");
        assert_eq!(harness.state().tab as u8, Tab::Catalog as u8);

        // Switching to run-2 in the drawer must clear stale state and stay on Catalog
        harness.state_mut().select_run_in_place("run-2".into());
        assert_eq!(harness.state().run_id, "run-2");
        assert!(harness.state().run.is_none());
        assert!(!harness.state().snapshot_valid);
        assert!(harness.state().control_pending.is_none());
        assert_eq!(harness.state().tab as u8, Tab::Catalog as u8);
    }

    #[test]
    fn anchor_studio_creates_new_anchor_and_closes_on_success() {
        let (mut app, input, _output) = app();
        app.ops.insert("jarvis.anchor.create".into());
        let source = include_str!("../../../../examples/balance.json");
        app.session.source = source.into();
        app.session.editor = Some(crate::editor::Document::from_compiled_source(source).unwrap());
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run = snapshot();
        run.state.phase = "paused".into();
        run.observation = Some(Arc::new(
            serde_json::from_value(json!({
                "observation_id": "obs-14",
                "epoch": 3,
                "complete": true,
                "window": {"pid": 1, "window_id": 2, "title": "Bank", "foreground": true},
                "nodes": [],
                "screenshot": {"mime_type": "image/png", "base64": "", "width": 320, "height": 240}
            }))
            .unwrap(),
        ));
        app.run = Some(run);
        app.anchor_studio = Some(crate::anchor_studio::AnchorStudio::create_new(
            "run-1".into(),
            "obs-14".into(),
            3,
            320,
            240,
            "submit_btn".into(),
            crate::editor::PixelRect {
                x: 40,
                y: 50,
                width: 48,
                height: 24,
            },
            crate::editor::PixelRect {
                x: 20,
                y: 30,
                width: 120,
                height: 80,
            },
            crate::editor::PixelPoint { x: 24, y: 12 },
        ));

        let mut harness = harness(app);
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Create and insert visual anchor")
            .click();
        harness.run_steps(3);

        let req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req["op"], "jarvis.anchor.create");
        assert_eq!(req["params"]["run_id"], "run-1");
        assert_eq!(req["params"]["observation_id"], "obs-14");
        assert_eq!(req["params"]["epoch"], 3);
        assert_eq!(req["params"]["crop"]["width"], 48);
        assert_eq!(req["params"]["search"]["width"], 120);
        assert_eq!(req["params"]["click"]["x"], 24);

        // Apply backend success -> closes studio and inserts target into editor
        let mut req_pending = pending("jarvis.anchor.create", "submit_btn");
        req_pending.run_binding = Some("run-1".into());
        req_pending.source = Some(harness.state().session.source.clone());
        harness
            .state_mut()
            .apply_result(
                &req_pending,
                json!({
                    "visual": {
                        "png_base64": "test-only",
                        "sha256": "a".repeat(64),
                        "width": 48,
                        "height": 24,
                        "frame_width": 320,
                        "frame_height": 240,
                        "window_width": 320.0,
                        "window_height": 240.0,
                        "scale": 1.0,
                        "search": {"x": 20, "y": 30, "width": 120, "height": 80},
                        "click": {"x": 24, "y": 12}
                    }
                }),
            )
            .unwrap();
        assert!(harness.state().anchor_studio.is_none());
        assert_eq!(harness.state().tab as u8, Tab::Editor as u8);
        assert!(
            harness
                .state()
                .session
                .editor
                .as_ref()
                .unwrap()
                .visual_anchor("submit_btn")
                .is_some()
        );
    }

    #[test]
    fn anchor_studio_edits_existing_visual_target_and_invalidates_compilation() {
        let (mut app, _input, _output) = app();
        let mut doc: Value =
            serde_json::from_str(include_str!("../../../../examples/balance.json")).unwrap();
        doc["targets"]["submit_btn"] = json!({
            "visual": {
                "png_base64": "test-only",
                "sha256": "a".repeat(64),
                "width": 48,
                "height": 24,
                "frame_width": 320,
                "frame_height": 240,
                "window_width": 320.0,
                "window_height": 240.0,
                "scale": 1.0,
                "search": {"x": 10, "y": 20, "width": 100, "height": 60},
                "click": {"x": 10, "y": 10}
            }
        });
        let source = serde_json::to_string_pretty(&doc).unwrap();
        app.tab = Tab::Editor;
        app.session.source = source.clone();
        app.compiled_source = source.clone();
        app.capability_path = "visual.json".into();
        app.compiled_path = "visual.json".into();
        app.digest = "compiled-digest".into();
        app.capability = Some(serde_json::from_str(&source).unwrap());
        let document = crate::editor::Document::from_compiled_source(&source).unwrap();
        let anchor = document.visual_anchor("submit_btn").unwrap().clone();
        app.session.editor = Some(document);
        assert!(app.current_compilation());

        app.anchor_studio = Some(crate::anchor_studio::AnchorStudio::edit_existing(
            "submit_btn".into(),
            &anchor,
        ));
        {
            let studio = app.anchor_studio.as_mut().unwrap();
            studio.search = crate::editor::PixelRect {
                x: 25,
                y: 35,
                width: 140,
                height: 80,
            };
            studio.click = crate::editor::PixelPoint { x: 20, y: 12 };
        }

        let mut harness = harness(app);
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Save anchor changes")
            .click();
        harness.run_steps(3);

        assert!(harness.state().anchor_studio.is_none());
        assert_eq!(harness.state().tab as u8, Tab::Editor as u8);
        assert!(!harness.state().current_compilation());
        assert!(
            harness.state().session.can_undo(),
            "saving an anchor must be an undoable EditorSession step"
        );
        let updated = harness
            .state()
            .session
            .editor
            .as_ref()
            .unwrap()
            .visual_anchor("submit_btn")
            .unwrap();
        assert_eq!(updated.search.x, 25);
        assert_eq!(updated.search.width, 140);
        assert_eq!(updated.click.x, 20);
        assert_eq!(updated.click.y, 12);
    }

    #[test]
    fn approval_requires_one_explicit_click_and_exact_current_binding() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        let mut harness = harness(app);
        harness.run_steps(3);
        assert!(
            input.try_recv().is_err(),
            "drawing must not automatically approve"
        );
        harness
            .get_by_role_and_label(Role::Button, "Approve this action")
            .click();
        harness.run_steps(3);
        let sent: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(sent["op"], "jarvis.run.control");
        assert_eq!(sent["params"]["run_id"], "run-1");
        assert_eq!(sent["params"]["control"]["action_id"], "run-1:confirm");
        assert_eq!(sent["params"]["control"]["observation_id"], "obs-14");
        assert_eq!(sent["params"]["control"]["epoch"], 3);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Approve this action")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Approve this action")
            .click();
        harness.run_steps(3);
        assert!(
            input.try_recv().is_err(),
            "duplicate click must not submit another grant"
        );
    }

    #[test]
    fn missing_or_ambiguous_approval_evidence_never_enables_approval() {
        for case in 0..5 {
            let mut run = snapshot();
            match case {
                0 => run.pending_action_id.clear(),
                1 => run.state.observation.complete = false,
                2 => run.state.observation.matches = 2,
                3 => run.state.run_id = "foreign".into(),
                _ => run.state.epoch = 0,
            }
            assert!(run.approval("approve").is_err());
        }
    }

    #[test]
    fn visual_approval_requires_template_match_and_bound_full_capture() {
        assert!(visual_snapshot().approval("approve").is_ok());
        for case in 0..7 {
            let mut run = visual_snapshot();
            match case {
                0 => run.state.observation.visual = None,
                1 => run.state.observation.visual.as_mut().unwrap().target_id = "foreign".into(),
                2 => run.state.observation.visual.as_mut().unwrap().anchor_sha256 = "c".repeat(64),
                3 => run
                    .state
                    .observation
                    .visual
                    .as_mut()
                    .unwrap()
                    .frame_sha256
                    .clear(),
                4 => run.state.observation.visual.as_mut().unwrap().matched.x = u32::MAX,
                5 => {
                    Arc::make_mut(run.observation.as_mut().unwrap()).observation_id = "stale".into()
                }
                _ => {
                    Arc::make_mut(run.observation.as_mut().unwrap())
                        .screenshot
                        .width += 1
                }
            }
            assert!(run.approval("approve").is_err(), "case {case}");
        }
    }

    #[test]
    fn visual_approval_button_stays_disabled_without_latest_decoded_picture() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(visual_snapshot());
        let mut harness = harness(app);
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Approve this action")
            .click();
        harness.run_steps(3);
        assert!(
            input.try_recv().is_err(),
            "a visual approval cannot be reviewed without its decoded native capture"
        );
    }

    #[test]
    fn credential_editor_clears_and_rejection_never_echoes_key() {
        let (mut app, input, output) = app();
        app.tab = Tab::Diagnostics;
        app.key = "sensitive-test-key".into();
        let mut harness = harness(app);
        harness
            .get_by_role_and_label(Role::Button, "Set session credential")
            .click();
        harness.run_steps(3);
        assert!(harness.state().key.is_empty());
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["params"]["key"], "sensitive-test-key");
        output
            .send(Message::Reply {
                response: Response {
                    id: request["id"].as_str().unwrap().into(),
                    ok: false,
                    result: None,
                    error: Some(ApiError {
                        code: "bad".into(),
                        message: "sensitive-test-key rejected".into(),
                    }),
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);
        assert!(!harness.state().error.contains("sensitive-test-key"));
        assert!(harness.state().error.contains("cleared"));
    }

    #[test]
    fn canonical_compiler_error_reaches_editor_without_local_substitution() {
        let (mut app, input, output) = app();
        app.tab = Tab::Editor;
        app.session.source = "{\"invalid\":true}".into();
        let mut harness = harness(app);
        harness
            .get_by_role_and_label(Role::Button, "Compile")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["params"]["source"], "{\"invalid\":true}");
        output
            .send(Message::Reply {
                response: Response {
                    id: request["id"].as_str().unwrap().into(),
                    ok: false,
                    result: None,
                    error: Some(ApiError {
                        code: "E_COMPILE".into(),
                        message: "step save uses output before definition".into(),
                    }),
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);
        assert_eq!(
            harness.state().compiler_error,
            "E_COMPILE: step save uses output before definition"
        );
        assert!(!harness.state().current_compilation());
    }

    #[test]
    fn changed_path_invalidates_compiled_identity_and_stale_load_is_discarded() {
        let (mut app, _, _) = app();
        app.capability = Some(serde_json::from_value::<Capability>(json!({"schema_version":1,"id":"test","revision":"1","description":"","parameters":[],"steps":[]})).unwrap());
        app.session.source = "original".into();
        app.compiled_source = "original".into();
        app.digest = "hash".into();
        app.capability_path = "/a.json".into();
        app.compiled_path = "/a.json".into();
        assert!(app.current_compilation());
        app.capability_path = "/b.json".into();
        assert!(!app.current_compilation());
        let response = json!({"source":"replacement","digest":"other","capability":{"schema_version":1,"id":"test","revision":"2","description":"","parameters":[],"steps":[]}});
        assert!(
            app.apply_result(&pending("jarvis.capability.read", "/a.json"), response)
                .is_err()
        );
        assert_eq!(app.session.source, "original");
    }

    #[test]
    fn old_or_foreign_run_snapshots_do_not_replace_current_state() {
        let (mut app, _, _) = app();
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        for (epoch, sequence, run_id) in [(2, 15, "run-1"), (3, 13, "run-1"), (3, 15, "other")] {
            let value = json!({"run_id":run_id,"state":{"run_id":run_id,"epoch":epoch,"sequence":sequence},"finished":false,"records":[]});
            assert!(
                app.apply_result(&pending("jarvis.run.get", "run-1"), value)
                    .is_err()
            );
            assert_eq!(app.run.as_ref().unwrap().state.sequence, 14);
        }
    }

    #[test]
    fn failed_latest_snapshot_disables_stale_approval_until_fresh_snapshot() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.pending
            .insert("bad".into(), pending("jarvis.run.get", "run-1"));
        app.reply(
            &egui::Context::default(),
            Response {
                id: "bad".into(),
                ok: true,
                result: Some(json!({"run_id":"run-1","state":"malformed"})),
                error: None,
            },
            None,
            None,
        );
        assert!(!app.snapshot_valid);
        let mut harness = harness(app);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Approve this action")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Approve this action")
            .click();
        harness.run_steps(3);
        assert!(
            input.try_recv().is_err(),
            "a stale visible binding cannot authorize input"
        );
        let fresh = json!({
            "run_id":"run-1", "state": {"run_id":"run-1","session_id":"desktop-1","epoch":3,"sequence":14,
                "phase":"awaiting_approval","capability_sha256":"abc","step_index":0,
                "observation":{"id":"obs-14","target_id":"node-7","matches":1,"complete":true,"actionable":true}},
            "finished":false,"pending_action_id":"run-1:confirm","records":[], "total_records":0
        });
        harness
            .state_mut()
            .apply_result(&pending("jarvis.run.get", "run-1"), fresh)
            .unwrap();
        harness.run_steps(3);
        assert!(harness.state().snapshot_valid);
        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Approve this action")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            input.try_recv().is_err(),
            "fresh status restores choice without automatic approval"
        );
    }

    #[test]
    fn admission_failure_is_rendered_as_finished_with_error() {
        let (mut app, _, _) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run = snapshot();
        run.finished = true;
        run.state.phase = "admitted".into();
        run.error = "capture_permission: denied".into();
        app.run = Some(run);
        let harness = harness(app);
        assert!(
            harness
                .query_by_label("Finished with error · Admitted")
                .is_some()
        );
    }

    #[test]
    fn pending_diagnostics_job_never_applies_a_result_or_blocks_explicit_approval() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.doctor =
            AsyncResult::Loaded(Payload::from_value(json!({"qualification":"old_result"})));
        assert!(
            app.resolve_job(
                pending("jarvis.doctor", ""),
                json!({"job_id":"job-1","status":"pending"})
            )
            .unwrap()
            .is_none()
        );
        assert!(app.doctor.is_loading());
        assert_eq!(
            app.doctor.value().unwrap().raw["qualification"],
            "old_result",
            "pending job receipt must preserve previous result while loading"
        );
        assert!(app.busy("jarvis.doctor"));
        assert_eq!(app.notice, "Diagnostics check · pending");
        // A pending job is polled 600 ms after its receipt. Pin the deadline so a
        // slow runner that takes longer than that to build the harness cannot
        // send a legitimate jarvis.job.get poll before the no-request assertion.
        app.jobs.get_mut("job-1").unwrap().next_poll = Instant::now() + Duration::from_secs(600);
        let mut harness = harness(app);
        assert!(
            input.try_recv().is_err(),
            "pending jobs do not approve native actions"
        );
        harness
            .get_by_role_and_label(Role::Button, "Approve this action")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.run.control");
        assert_eq!(request["params"]["control"]["observation_id"], "obs-14");
        assert!(harness.state().doctor.is_loading());
        let result = harness.state_mut().resolve_job(pending("jarvis.job.get", "job-1"), json!({"job_id":"job-1","operation":"jarvis.doctor","status":"succeeded","result":{"qualification":"not_tested"}})).unwrap().unwrap();
        harness
            .state_mut()
            .apply_result(&result.0, result.1)
            .unwrap();
        assert_eq!(
            harness.state().doctor.loaded().unwrap().raw["qualification"],
            "not_tested"
        );
        assert_eq!(
            harness
                .state()
                .doctor
                .loaded()
                .unwrap()
                .parsed
                .as_ref()
                .unwrap()
                .qualification,
            "not_tested"
        );
        assert_eq!(harness.state().notice, "Diagnostics check completed.");
        assert!(!harness.state().busy("jarvis.doctor"));
    }

    #[test]
    fn asynchronous_jobs_reject_misbound_and_unsuccessful_results() {
        for payload in [
            json!({"job_id":"other","operation":"jarvis.doctor","status":"succeeded","result":{"qualification":"passed"}}),
            json!({"job_id":"job-1","operation":"jarvis.evidence.verify","status":"succeeded","result":{"verdict":"passed"}}),
            json!({"job_id":"job-1","operation":"jarvis.doctor","status":"running","result":{"qualification":"passed"}}),
            json!({"job_id":"job-1","operation":"jarvis.doctor","status":"failed","error":"capture denied"}),
            json!({"job_id":"job-1","operation":"jarvis.doctor","status":"cancelled"}),
        ] {
            let (mut app, _, _) = app();
            app.resolve_job(
                pending("jarvis.doctor", ""),
                json!({"job_id":"job-1","status":"pending"}),
            )
            .unwrap();
            assert!(
                app.resolve_job(pending("jarvis.job.get", "job-1"), payload)
                    .is_err()
            );
            assert!(app.doctor.loaded().is_none());
            assert!(app.evidence.loaded().is_none());
            assert!(
                matches!(app.doctor, AsyncResult::Failed { .. }),
                "a rejected job must surface as a failed diagnostics state"
            );
        }
    }

    #[test]
    fn asynchronous_evidence_keeps_original_run_binding() {
        let (mut app, _, _) = app();
        app.run_id = "run-1".into();
        app.resolve_job(
            pending("jarvis.evidence.verify", "run-1"),
            json!({"job_id":"job-1","status":"pending"}),
        )
        .unwrap();
        app.run_id = "run-2".into();
        let result = app.resolve_job(pending("jarvis.job.get", "job-1"), json!({"job_id":"job-1","operation":"jarvis.evidence.verify","status":"succeeded","result":{"verdict":"passed"}})).unwrap().unwrap();
        assert!(app.apply_result(&result.0, result.1).is_err());
        assert!(app.evidence.loaded().is_none());
    }

    #[test]
    fn job_polls_are_spaced_and_do_not_clear_visible_failures() {
        let (mut app, input, _output) = app();
        app.resolve_job(
            pending("jarvis.doctor", ""),
            json!({"job_id":"job-1","status":"pending"}),
        )
        .unwrap();
        app.error = "A prior control was refused.".into();
        app.poll(&egui::Context::default());
        assert!(
            input.try_recv().is_err(),
            "job receipt does not start an immediate polling loop"
        );
        app.jobs.get_mut("job-1").unwrap().next_poll = Instant::now();
        app.poll(&egui::Context::default());
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.job.get");
        assert_eq!(request["params"], json!({"id":"job-1"}));
        assert_eq!(app.error, "A prior control was refused.");
        app.poll(&egui::Context::default());
        assert!(
            input.try_recv().is_err(),
            "one pending poll must not produce duplicate requests"
        );
    }

    #[test]
    fn hung_job_stops_at_deadline_without_reissuing_the_operation() {
        let (mut app, input, _output) = app();
        let mut original = pending("jarvis.evidence.export", "run-1");
        original.sent = Instant::now() - Duration::from_secs(46);
        app.resolve_job(original, json!({"job_id":"job-1","status":"pending"}))
            .unwrap();
        app.poll(&egui::Context::default());
        assert!(!app.is_connected());
        assert!(app.jobs.is_empty());
        assert!(input.try_recv().is_err());
        assert!(app.error.contains("no operation was retried"));
    }

    #[test]
    fn typed_money_keeps_minor_units_and_boolean_is_not_a_string() {
        let mut input = Input {
            parameter: Parameter {
                name: "amount".into(),
                kind: "money".into(),
                sensitive: false,
            },
            text: "125000".into(),
            currency: "USD".into(),
            boolean: false,
        };
        assert_eq!(
            input.value().unwrap(),
            json!({"type":"money","integer":125000,"currency":"USD"})
        );
        input.text = "1250.00".into();
        assert!(input.value().is_err());
        input.parameter.kind = "boolean".into();
        input.boolean = true;
        assert_eq!(
            input.value().unwrap(),
            json!({"type":"boolean","boolean":true})
        );
    }

    #[test]
    fn offline_trace_action_uses_only_the_offline_operation() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Evidence;
        app.trace_path = "/run/trace.json".into();
        let mut harness = harness(app);
        harness
            .get_by_role_and_label(Role::Button, "Load offline trace")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.trace.load");
        assert!(input.try_recv().is_err());
    }

    #[test]
    fn assisted_recovery_requires_opt_in_and_one_explicit_request() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run = snapshot();
        run.state.phase = "paused".into();
        run.assistance_readiness.blocking_reasons =
            vec!["assisted mode was not enabled for this invocation".into()];
        app.run = Some(run);
        let mut harness = harness(app);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Request one assisted recovery")
                .accesskit_node()
                .is_disabled()
        );
        assert!(input.try_recv().is_err());
        {
            let state = harness.state_mut();
            state.run_assisted = true;
            let run = state.run.as_mut().unwrap();
            run.assisted = true;
            run.assistance_readiness.eligible = true;
            run.assistance_readiness.eligible_targets = vec!["Back".into()];
            run.assistance_readiness.blocking_reasons.clear();
        }
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Request one assisted recovery")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.run.assist");
        assert_eq!(request["params"], json!({"run_id":"run-1"}));
        assert!(
            harness.state().control_pending.is_none(),
            "jarvis.run.assist must not lock control_pending"
        );
        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Cancel run")
                .accesskit_node()
                .is_disabled(),
            "Cancel run must stay enabled while recovery is requested"
        );
        assert!(
            input.try_recv().is_err(),
            "assistance must not automatically resume"
        );
    }

    #[test]
    fn assisted_recovery_displays_blocking_reasons_and_disables_request() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run = snapshot();
        run.state.phase = "paused".into();
        run.assisted = true;
        run.assistance_readiness.eligible = false;
        run.assistance_readiness.blocking_reasons = vec![
            "Gemini credential unavailable".into(),
            "no unique enabled Back or Dismiss button is observed".into(),
        ];
        app.run = Some(run);
        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Request one assisted recovery")
                .accesskit_node()
                .is_disabled()
        );
        let _ = harness.get_by_label("Recovery blocked: Gemini credential unavailable");
        let _ = harness
            .get_by_label("Recovery blocked: no unique enabled Back or Dismiss button is observed");
        assert!(input.try_recv().is_err());
    }

    #[test]
    fn cancel_recovery_and_cancel_run_remain_enabled_while_recovery_runs() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run = snapshot();
        run.state.phase = "paused".into();
        run.assisted = true;
        run.assistance = "running".into();
        run.assistance_readiness.running = true;
        run.assistance_readiness.eligible = false;
        run.assistance_readiness.blocking_reasons =
            vec!["assisted recovery is already running".into()];
        app.run = Some(run);
        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Cancel run")
                .accesskit_node()
                .is_disabled(),
            "Cancel run must stay enabled while recovery is running"
        );
        harness
            .get_by_role_and_label(Role::Button, "Cancel recovery")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.run.assist.cancel");
        assert_eq!(request["params"], json!({"run_id":"run-1"}));
    }

    #[test]
    fn paused_capture_releases_ui_control_lock_without_reducing_workflow_sequence() {
        let (mut app, _, _) = app();
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.control_pending = Some((3, 14, "old-capture".into()));
        let value = json!({"run_id":"run-1","state":{"run_id":"run-1","session_id":"desktop-1","epoch":3,"sequence":14,"phase":"paused"},
            "finished":false,"records":[],"total_records":0,
            "observation":{"observation_id":"new-capture","epoch":3,"complete":true,"window":{"pid":1,"window_id":1,"title":"Bank","foreground":true},"nodes":[],
                "screenshot":{"mime_type":"image/png","base64":"","width":1,"height":1}}});
        app.apply_result(&pending("jarvis.run.get", "run-1"), value)
            .unwrap();
        assert!(app.control_pending.is_none());
        assert_eq!(app.run.as_ref().unwrap().state.sequence, 14);
    }

    #[test]
    fn finished_control_notice_does_not_keep_waiting_in_either_response_order() {
        for response_first in [true, false] {
            let (mut app, _, _) = app();
            app.run_id = "run-1".into();
            app.run = Some(snapshot());
            app.control_pending = Some((3, 14, "old-capture".into()));
            let completed = json!({"run_id":"run-1","state":{"run_id":"run-1","session_id":"desktop-1","epoch":4,"sequence":15,"phase":"cancelled"},"finished":true,"records":[],"total_records":0});
            if response_first {
                app.apply_result(&pending("jarvis.run.control", "run-1"), json!({}))
                    .unwrap();
            }
            app.apply_result(&pending("jarvis.run.get", "run-1"), completed)
                .unwrap();
            if !response_first {
                app.apply_result(&pending("jarvis.run.control", "run-1"), json!({}))
                    .unwrap();
            }
            assert_eq!(app.notice, "Coordinator state: Finished · Cancelled");
        }
    }

    #[test]
    fn watchdog_stops_connection_without_retrying_uncertain_request() {
        let (mut app, input, _output) = app();
        let mut request = pending("jarvis.run.control", "run-1");
        request.sent = Instant::now() - Duration::from_secs(31);
        app.pending.insert("uncertain".into(), request);
        app.poll(&egui::Context::default());
        assert!(!app.is_connected());
        assert!(app.pending.is_empty());
        assert!(app.error.contains("no operation was retried"));
        assert!(input.try_recv().is_err());
    }

    fn sample_diagnostic(core_ready: bool, gemini_configured: bool) -> Value {
        json!({
            "platform": "darwin",
            "architecture": "arm64",
            "gemini_configured": gemini_configured,
            "binaries": {"broker": true, "bank": true, "verifier": true},
            "qualification": "not_tested",
            "gusset": "not_linked",
            "ready": core_ready,
            "checks": [
                {
                    "id": "binaries",
                    "label": "Native binaries",
                    "scope": "core",
                    "status": "pass",
                    "detail": "broker, bank, and verifier binaries are present."
                },
                {
                    "id": "gusset",
                    "label": "Policy engine (gusset)",
                    "scope": "core",
                    "status": "warn",
                    "detail": "In-process policy engine is not linked in this cgo-off build.",
                    "remediation": "This is expected for standard cgo-off builds."
                },
                {
                    "id": "accessibility",
                    "label": "Accessibility",
                    "scope": "core",
                    "status": if core_ready { "pass" } else { "fail" },
                    "detail": if core_ready { "macOS Accessibility permission is granted." } else { "macOS Accessibility permission is denied." },
                    "remediation": if core_ready { "" } else { "Open System Settings > Privacy & Security > Accessibility and enable JarvisWorkbench.app." }
                },
                {
                    "id": "screen_capture",
                    "label": "Screen capture",
                    "scope": "core",
                    "status": if core_ready { "pass" } else { "fail" },
                    "detail": if core_ready { "macOS Screen Recording permission is granted." } else { "macOS Screen Recording permission is denied." },
                    "remediation": if core_ready { "" } else { "Open System Settings > Privacy & Security > Screen & System Audio Recording and enable JarvisWorkbench.app." }
                },
                {
                    "id": "gemini_credential",
                    "label": "Gemini credential",
                    "scope": "discovery",
                    "status": if gemini_configured { "pass" } else { "warn" },
                    "detail": if gemini_configured { "Gemini credential is configured." } else { "Gemini credential is not configured." },
                    "remediation": if gemini_configured { "" } else { "Set GEMINI_API_KEY or enter a session key in Diagnostics." }
                }
            ]
        })
    }

    #[test]
    fn inputs_tab_discovers_profiles_and_lists_keys_without_calling_inputs_get() {
        let (mut app, input, _output) = app();
        mark_connecting(&mut app);
        app.ops.clear();
        app.apply_result(
            &pending("hello", ""),
            json!({
                "protocol": 1,
                "ops": [
                    "jarvis.catalog.list",
                    "jarvis.inputs.profiles",
                    "jarvis.inputs.list-keys",
                    "jarvis.inputs.put",
                    "jarvis.inputs.delete",
                    "jarvis.inputs.get"
                ]
            }),
        )
        .unwrap();
        let first: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        let second: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(first["op"], "jarvis.catalog.list");
        assert_eq!(second["op"], "jarvis.inputs.profiles");
        assert!(input.try_recv().is_err());

        app.apply_result(
            &pending("jarvis.inputs.profiles", ""),
            json!({
                "profiles": [{
                    "application": "vani",
                    "tenant": "vani",
                    "parameters": [
                        {"name": "email", "type": "string", "sensitive": true},
                        {"name": "phone", "type": "string", "sensitive": true}
                    ]
                }]
            }),
        )
        .unwrap();
        let list_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(list_req["op"], "jarvis.inputs.list-keys");
        assert_eq!(list_req["params"]["application"], "vani");
        assert!(input.try_recv().is_err());

        app.apply_result(
            &pending("jarvis.inputs.list-keys", "vani"),
            json!({"keys": ["email"]}),
        )
        .unwrap();
        app.tab = Tab::Inputs;
        let mut harness = harness(app);
        harness.run_steps(3);
        assert!(harness.query_by_label("Stored").is_some());
        assert!(harness.query_by_label("Unset").is_some());
        assert!(
            input.try_recv().is_err(),
            "rendering Inputs tab must never call jarvis.inputs.get"
        );
    }

    #[test]
    fn inputs_tab_save_clears_buffer_and_redacts_errors() {
        let (mut app, input, output) = app();
        app.tab = Tab::Inputs;
        app.apply_result(
            &pending("jarvis.inputs.profiles", ""),
            json!({
                "profiles": [{
                    "application": "vani",
                    "tenant": "vani",
                    "parameters": [
                        {"name": "email", "type": "string", "sensitive": true}
                    ]
                }]
            }),
        )
        .unwrap();
        let _ = input.try_recv().unwrap(); // jarvis.inputs.list-keys
        app.pending.clear();
        app.inputs_drafts
            .insert("email".into(), "secret-contact@example.com".into());

        let mut harness = harness(app);
        harness.get_by_role_and_label(Role::Button, "Save").click();
        harness.run_steps(3);

        assert!(
            harness
                .state()
                .inputs_drafts
                .get("email")
                .is_none_or(String::is_empty),
            "secret buffer must clear immediately on submit"
        );
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.inputs.put");
        assert_eq!(request["params"]["application"], "vani");
        assert_eq!(request["params"]["key"], "email");
        assert_eq!(
            request["params"]["value"],
            json!({"type": "string", "text": "secret-contact@example.com"})
        );

        output
            .send(Message::Reply {
                response: Response {
                    id: request["id"].as_str().unwrap().into(),
                    ok: false,
                    result: None,
                    error: Some(ApiError {
                        code: "E_JARVIS".into(),
                        message: "secret-contact@example.com failed".into(),
                    }),
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);
        assert!(!harness.state().error.contains("secret-contact@example.com"));
        assert!(harness.state().error.contains("cleared"));
    }

    #[test]
    fn inputs_tab_delete_dispatches_delete_and_redacts_errors() {
        let (mut app, input, output) = app();
        app.tab = Tab::Inputs;
        app.apply_result(
            &pending("jarvis.inputs.profiles", ""),
            json!({
                "profiles": [{
                    "application": "vani",
                    "tenant": "vani",
                    "parameters": [
                        {"name": "email", "type": "string", "sensitive": true}
                    ]
                }]
            }),
        )
        .unwrap();
        let _ = input.try_recv().unwrap(); // jarvis.inputs.list-keys
        app.pending.clear();
        app.stored_input_keys.insert("email".into());

        let mut harness = harness(app);
        harness
            .get_by_role_and_label(Role::Button, "Delete")
            .click();
        harness.run_steps(3);

        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.inputs.delete");
        assert_eq!(request["params"]["application"], "vani");
        assert_eq!(request["params"]["key"], "email");

        output
            .send(Message::Reply {
                response: Response {
                    id: request["id"].as_str().unwrap().into(),
                    ok: false,
                    result: None,
                    error: Some(ApiError {
                        code: "E_JARVIS".into(),
                        message: "secret-delete-leak".into(),
                    }),
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);
        assert!(!harness.state().error.contains("secret-delete-leak"));
        assert!(harness.state().error.contains("refused"));
    }

    #[test]
    fn job_timeout_issues_cancel_and_keeps_backend_connected() {
        let (mut app, input, _output) = app();
        app.ops.insert("jarvis.job.cancel".into());
        let mut original = pending("jarvis.evidence.export", "run-1");
        original.sent = Instant::now() - Duration::from_secs(46);
        app.resolve_job(original, json!({"job_id":"job-1","status":"pending"}))
            .unwrap();
        app.poll(&egui::Context::default());
        assert!(app.is_connected());
        assert!(!app.backend().unwrap().is_stopped());
        assert!(app.jobs.is_empty());
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.job.cancel");
        assert_eq!(request["params"], json!({"id":"job-1"}));
        assert!(input.try_recv().is_err());
        app.reply(
            &egui::Context::default(),
            Response {
                id: request["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(json!({
                    "job_id": "job-1",
                    "operation": "jarvis.evidence.export",
                    "status": "cancelled",
                    "error": "context canceled"
                })),
                error: None,
            },
            None,
            None,
        );
        assert!(app.is_connected());
        assert!(app.notice.contains("cancelled"));
    }

    #[test]
    fn cancel_button_on_job_row_issues_cancel_rpc() {
        let (mut app, input, _output) = app();
        app.ops.insert("jarvis.job.cancel".into());
        app.resolve_job(
            pending("jarvis.doctor", ""),
            json!({"job_id":"job-cancel-1","status":"pending"}),
        )
        .unwrap();
        let mut harness = harness(app);
        harness
            .get_by_role_and_label(Role::Button, "Cancel")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.job.cancel");
        assert_eq!(request["params"], json!({"id":"job-cancel-1"}));
        assert!(harness.state().is_connected());
        assert!(harness.state().jobs.is_empty());
    }

    #[test]
    fn read_only_timeout_expires_only_that_request_and_ignores_late_reply() {
        let (mut app, _input, _output) = app();
        let mut stale = pending("jarvis.run.get", "run-1");
        stale.sent = Instant::now() - Duration::from_secs(31);
        app.pending.insert("stale-read".into(), stale);
        app.pending
            .insert("fresh-read".into(), pending("jarvis.catalog.list", ""));
        app.poll(&egui::Context::default());
        assert!(app.is_connected());
        assert!(!app.backend().unwrap().is_stopped());
        assert!(!app.pending.contains_key("stale-read"));
        assert!(app.pending.contains_key("fresh-read"));
        assert!(!app.snapshot_valid);
        assert!(app.error.contains("jarvis.run.get"));

        // Late reply for the expired read-only request must be discarded without disconnecting.
        app.reply(
            &egui::Context::default(),
            Response {
                id: "stale-read".into(),
                ok: true,
                result: Some(json!({"run_id":"run-1"})),
                error: None,
            },
            None,
            None,
        );
        assert!(app.is_connected());
        assert!(!app.backend().unwrap().is_stopped());

        // Tombstone set stays bounded to MAX_EXPIRED_REQUESTS.
        for i in 0..100 {
            app.record_expired_request(format!("expired-{i}"));
        }
        assert_eq!(app.expired_requests.len(), super::MAX_EXPIRED_REQUESTS);
    }

    #[test]
    fn attaching_new_backend_clears_stale_session_state() {
        let (mut app, _input, _output) = app();
        let ctx = egui::Context::default();
        let tex = ctx.load_texture(
            "stale-frame",
            egui::ColorImage::filled([1, 1], egui::Color32::WHITE),
            egui::TextureOptions::LINEAR,
        );
        app.run_id = "run-stale".into();
        app.run = Some(snapshot());
        app.run_list.total_runs = 2;
        app.run_list_updated = Some(Instant::now());
        app.snapshot_valid = true;
        app.records.push(
            serde_json::from_value(json!({
                "kind": "step",
                "action_id": "act-1",
                "actor": "workflow",
                "epoch": 3,
                "reason": "old"
            }))
            .unwrap(),
        );
        app.total_records = 1;
        app.selected_record = Some(0);
        app.displayed_observation = visual_snapshot().observation;
        app.texture = Some(("obs-14".into(), tex));
        app.image_error = "old image error".into();
        app.control_pending = Some((3, 14, "obs-14".into()));
        app.evidence = AsyncResult::Loaded(Payload::from_value(json!({"verdict": "passed"})));
        app.doctor = AsyncResult::Loaded(Payload::from_value(json!({"ok": true})));
        app.discovery_id = "disc-1".into();
        app.discovery = AsyncResult::Loaded(Payload::from_value(json!({"state": "running"})));
        app.discovery_finished = false;

        let (new_backend, new_input, _new_output) = Backend::test_pair();
        app.attach_new_backend(
            new_backend,
            PathBuf::from("unused-test-backend"),
            PathBuf::from("/test-root"),
        );
        let hello: Value = serde_json::from_slice(&new_input.try_recv().unwrap()).unwrap();
        assert_eq!(hello["op"], "hello");

        let state = &app;
        assert!(state.run_id.is_empty());
        assert!(state.run.is_none());
        assert_eq!(state.run_list.total_runs, 0);
        assert!(state.run_list_updated.is_none());
        assert!(!state.snapshot_valid);
        assert!(state.records.is_empty());
        assert_eq!(state.total_records, 0);
        assert!(state.selected_record.is_none());
        assert!(state.displayed_observation.is_none());
        assert!(state.texture.is_none());
        assert!(state.image_error.is_empty());
        assert!(state.control_pending.is_none());
        assert!(state.evidence.value().is_none());
        assert!(state.doctor.value().is_none());
        assert!(state.discovery_id.is_empty());
        assert!(state.discovery.value().is_none());
        assert!(state.discovery_finished);
    }

    #[test]
    fn error_banner_renders_copy_and_dismiss_and_diagnostics_shows_stderr() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Diagnostics;
        app.error = "Simulated backend diagnostic error".into();
        app.stderr.push_raw_line("stderr diagnostic line 1");
        let mut harness = harness(app);
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Copy")
                .is_some()
        );
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Dismiss")
                .is_some()
        );
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Copy stderr")
                .is_some()
        );
        assert!(harness.query_by_label("stderr diagnostic line 1").is_some());
        harness
            .get_by_role_and_label(Role::Button, "Dismiss")
            .click();
        harness.run_steps(3);
        assert!(harness.state().error.is_empty());
    }

    #[test]
    fn hello_enqueues_catalog_list_and_doctor_automatically() {
        let (mut app, input, _output) = app();
        mark_connecting(&mut app);
        app.ops.clear();
        app.apply_result(
            &pending("hello", ""),
            json!({"protocol": 1, "ops": ["jarvis.catalog.list", "jarvis.doctor"]}),
        )
        .unwrap();
        let first: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        let second: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(first["op"], "jarvis.catalog.list");
        assert_eq!(second["op"], "jarvis.doctor");
        assert!(app.tab == Tab::Catalog);
    }

    #[test]
    fn readiness_banner_surfaces_core_failures_and_opens_structured_diagnostics() {
        let (mut app, _input, _output) = app();
        app.ops.insert("jarvis.doctor".into());
        app.tab = Tab::Catalog;
        app.apply_result(
            &pending("jarvis.doctor", ""),
            sample_diagnostic(false, false),
        )
        .unwrap();

        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            harness
                .query_by_label(
                    "Host readiness: 2 core check(s) failed (Accessibility, Screen capture)"
                )
                .is_some()
        );
        harness
            .get_by_role_and_label(Role::Button, "Open Diagnostics")
            .click();
        harness.run_steps(3);
        assert!(harness.state().tab == Tab::Diagnostics);
        assert!(
            harness
                .query_by_label("Host readiness: action required")
                .is_some()
        );
        assert!(harness.query_by_label("[PASS]").is_some());
        assert_eq!(harness.query_all_by_label("[WARN]").count(), 2);
        assert_eq!(harness.query_all_by_label("[FAIL]").count(), 2);
        assert!(
            harness
                .query_by_label("Remediation: Open System Settings > Privacy & Security > Accessibility and enable JarvisWorkbench.app.")
                .is_some()
        );
        assert!(
            harness
                .query_by_label("Technical details (JSON) · 128 KiB preview limit")
                .is_some()
        );
    }

    #[test]
    fn discovery_gates_on_gemini_credential_and_key_set_refreshes_doctor() {
        let (mut app, input, _output) = app();
        app.ops.insert("jarvis.doctor".into());
        app.tab = Tab::Discovery;
        app.discovery_task = "Extract member balance".into();
        app.apply_result(
            &pending("jarvis.doctor", ""),
            sample_diagnostic(true, false),
        )
        .unwrap();

        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Start discovery")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Configure Gemini key")
            .click();
        harness.run_steps(2);
        assert!(harness.state().tab == Tab::Diagnostics);

        harness
            .state_mut()
            .apply_result(&pending("jarvis.key.set", ""), json!({"configured": true}))
            .unwrap();
        let refresh: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(refresh["op"], "jarvis.doctor");

        harness.state_mut().pending.clear();
        harness
            .state_mut()
            .apply_result(&pending("jarvis.doctor", ""), sample_diagnostic(true, true))
            .unwrap();
        harness.state_mut().tab = Tab::Discovery;
        harness.run_steps(2);
        assert!(
            harness
                .query_by_label("Gemini credential: configured")
                .is_some()
        );
        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Start discovery")
                .accesskit_node()
                .is_disabled()
        );
    }

    #[test]
    fn filtered_timeline_supports_runs_exceeding_4096_records_without_truncation_error() {
        let (mut app, input, _output) = app();
        app.run_id = "run-long".into();
        app.timeline_filter = TimelineFilter {
            query: "stale".into(),
            kind: "control_refused".into(),
            stage: "before".into(),
            actor: "operator".into(),
            epoch: "2".into(),
            refusals_only: true,
            offset: 200,
        };
        assert!(app.request_run_get());
        let req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req["op"], "jarvis.run.get");
        assert_eq!(req["params"]["run_id"], "run-long");
        assert_eq!(req["params"]["query"], "stale");
        assert_eq!(req["params"]["kind"], "control_refused");
        assert_eq!(req["params"]["stage"], "before");
        assert_eq!(req["params"]["actor"], "operator");
        assert_eq!(req["params"]["epoch"], 2);
        assert_eq!(req["params"]["refusals_only"], true);
        assert_eq!(req["params"]["offset"], 200);
        assert_eq!(req["params"]["limit"], TIMELINE_PAGE_SIZE);

        let mut paged_pending = pending("jarvis.run.get", "run-long");
        paged_pending.paged = true;
        paged_pending.offset = 200;
        let reply = json!({
            "run_id": "run-long",
            "state": {"run_id":"run-long","session_id":"desktop-1","epoch":2,"sequence":5000,"phase":"completed"},
            "finished": true,
            "total_records": 5000,
            "matched_records": 202,
            "offset": 200,
            "records": [
                {"kind":"control_refused","stage":"before","action_id":"act-200","actor":"operator","epoch":2,"reason":"stale approval"},
                {"kind":"control_refused","stage":"before","action_id":"act-201","actor":"operator","epoch":2,"reason":"stale approval"}
            ]
        });
        app.apply_result(&paged_pending, reply).unwrap();
        assert_eq!(app.total_records, 5000);
        assert_eq!(app.matched_records, 202);
        assert_eq!(app.records_offset, 200);
        assert_eq!(app.records.len(), 2);
        assert!(app.timeline_paged);
        assert!(app.snapshot_valid);
    }

    #[test]
    fn clicking_refusal_row_selects_record_and_requests_frame() {
        let (mut app, input, _output) = app();
        app.ops.insert("jarvis.frame.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.total_records = 2;
        app.matched_records = 2;
        app.records = serde_json::from_value(json!([
            {
                "kind": "observation",
                "stage": "before",
                "action_id": "act-1",
                "actor": "coordinator",
                "epoch": 3,
                "reason": ""
            },
            {
                "kind": "control_refused",
                "stage": "before",
                "action_id": "act-2",
                "actor": "operator",
                "epoch": 3,
                "reason": "approval stale",
                "observation": {
                    "observation_id": "obs-refused-2",
                    "epoch": 3,
                    "complete": true,
                    "window": {"pid":1,"window_id":2,"title":"Bank","foreground":true},
                    "nodes": [],
                    "screenshot": {"mime_type":"image/png","base64":"","width":32,"height":32}
                }
            }
        ]))
        .unwrap();

        let mut harness = harness(app);
        harness.run_steps(2);
        harness
            .get_by_label("Refusals and unresolved outcomes")
            .click();
        harness.run_steps(2);
        harness
            .get_by_label("2 · Control refused · act-2 · epoch 3 · approval stale")
            .click();
        harness.run_steps(2);

        assert_eq!(harness.state().selected_record, Some(1));
        let req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req["op"], "jarvis.frame.get");
        assert_eq!(
            req["params"],
            json!({"run_id":"run-1","observation_id":"obs-refused-2"})
        );
    }

    #[test]
    fn picking_node_inserts_semantic_target_syncs_source_and_requires_recompilation() {
        let (mut app, _input, _output) = app();
        let source = include_str!("../../../../examples/balance.json");
        app.session.load_baseline(source.into());
        app.compiled_source = source.into();
        app.digest = "sha256:compiled".into();
        app.capability = Some(serde_json::from_str(source).unwrap());
        app.session.editor = Some(Document::from_compiled_source(source).unwrap());
        assert!(app.current_compilation());

        let obs: Observation = serde_json::from_value(json!({
            "observation_id": "obs-pick",
            "epoch": 3,
            "complete": true,
            "window": {
                "pid": 1,
                "window_id": 2,
                "title": "Bank",
                "foreground": true,
                "bounds": {"x": 100.0, "y": 50.0, "width": 400.0, "height": 300.0},
                "scale": 2.0
            },
            "nodes": [
                {
                    "id": "n-form",
                    "role": "group",
                    "name": "Lookup Form",
                    "value": null,
                    "enabled": true,
                    "editable": false,
                    "actions": [],
                    "native_path": [0],
                    "bounds": {"x": 100.0, "y": 50.0, "width": 400.0, "height": 300.0}
                },
                {
                    "id": "n-btn",
                    "role": "button",
                    "name": "Export CSV",
                    "value": null,
                    "enabled": true,
                    "editable": false,
                    "actions": ["press"],
                    "native_path": [0, 1],
                    "identifier": "btn-export",
                    "bounds": {"x": 140.0, "y": 90.0, "width": 100.0, "height": 32.0}
                }
            ],
            "screenshot": {"mime_type":"image/png","base64":"","width":800,"height":600}
        }))
        .unwrap();

        // Hit-test at 2x HiDPI pixel (120, 100) -> logical (160, 100), inside n-btn.
        let hit = hit_test_pixel(&obs.nodes, &obs.window, &obs.screenshot, 120.0, 100.0).unwrap();
        assert_eq!(hit, 1);
        let ancestor = parent_ancestor_name(&obs.nodes, hit);
        assert_eq!(ancestor, "Lookup Form");

        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run = snapshot();
        run.observation = Some(Arc::new(obs));
        app.run = Some(run);

        let mut harness = harness(app);
        harness.run_steps(2);
        // Click the node in the hierarchical accessibility tree, then click "Pick as target".
        harness
            .get_by_label("button · Export CSV (#btn-export)")
            .click();
        harness.run_steps(2);
        assert_eq!(harness.state().picked_node_id.as_deref(), Some("n-btn"));
        assert_eq!(harness.state().pick_target_key, "export_csv");

        harness
            .get_by_role_and_label(Role::Button, "Pick as target")
            .click();
        harness.run_steps(2);

        let state = harness.state();
        assert!(state.tab == Tab::Editor);
        assert!(
            !state.current_compilation(),
            "picking a semantic target must require canonical compilation before execution"
        );
        let updated: Value = serde_json::from_str(&state.session.source).unwrap();
        assert_eq!(
            updated["targets"]["export_csv"]["strategies"][0]["role"],
            "button"
        );
        assert_eq!(
            updated["targets"]["export_csv"]["strategies"][0]["name"],
            "Export CSV"
        );
        assert_eq!(
            updated["targets"]["export_csv"]["strategies"][0]["identifier"],
            "btn-export"
        );
        assert_eq!(
            updated["targets"]["export_csv"]["strategies"][0]["ancestor"],
            "Lookup Form"
        );
    }

    fn record_with_observation(
        action_id: &str,
        observation_id: Option<&str>,
    ) -> crate::model::Record {
        let observation = observation_id.map(|id| {
            json!({
                "observation_id": id,
                "epoch": 3,
                "complete": true,
                "window": {"pid": 1, "window_id": 2, "title": "Bank", "foreground": true},
                "nodes": [],
                "screenshot": {"mime_type": "image/png", "base64": "", "width": 32, "height": 32}
            })
        });
        serde_json::from_value(json!({
            "kind": "action",
            "stage": "after",
            "action_id": action_id,
            "actor": "worker",
            "epoch": 3,
            "observation": observation
        }))
        .unwrap()
    }

    fn frame_reply(id: &str, observation_id: &str) -> Message {
        Message::Reply {
            response: Response {
                id: id.into(),
                ok: true,
                result: Some(json!({
                    "observation": {
                        "observation_id": observation_id,
                        "epoch": 3,
                        "complete": true,
                        "window": {"pid": 1, "window_id": 2, "title": "Bank", "foreground": true},
                        "nodes": [],
                        "screenshot": {"mime_type": "image/png", "base64": "", "width": 2, "height": 2}
                    }
                })),
                error: None,
            },
            frame: Some(crate::transport::Frame {
                observation_id: observation_id.into(),
                image: egui::ColorImage::filled([2, 2], egui::Color32::GRAY),
            }),
            image_error: None,
        }
    }

    #[test]
    fn rapid_timeline_clicks_coalesce_into_single_followup_frame_request() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.frame.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.records = vec![
            record_with_observation("act-1", Some("obs-1")),
            record_with_observation("act-2", Some("obs-2")),
            record_with_observation("act-3", Some("obs-3")),
        ];
        app.total_records = 3;
        let mut harness = harness(app);
        harness.run_steps(2);

        harness
            .get_by_label("1 · Action · After · act-1 · Worker · epoch 3")
            .click();
        harness.run_steps(2);
        let first: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(first["op"], "jarvis.frame.get");
        assert_eq!(first["params"]["observation_id"], "obs-1");

        // Rapidly click obs-2 then obs-3 while obs-1 is still pending.
        harness
            .get_by_label("2 · Action · After · act-2 · Worker · epoch 3")
            .click();
        harness.run_steps(2);
        harness
            .get_by_label("3 · Action · After · act-3 · Worker · epoch 3")
            .click();
        harness.run_steps(2);

        assert!(
            harness.state().error.is_empty(),
            "rapid timeline clicks must not raise pending-request errors"
        );
        assert!(
            input.try_recv().is_err(),
            "queued selections must wait until the active jarvis.frame.get finishes"
        );
        assert_eq!(
            harness.state().desired_frame,
            Some(("run-1".into(), "obs-3".into()))
        );

        // First response arrives after selection moved to obs-3: discard silently and flush obs-3.
        output
            .send(frame_reply(first["id"].as_str().unwrap(), "obs-1"))
            .unwrap();
        harness.run_steps(2);

        assert!(
            harness.state().error.is_empty(),
            "superseded same-run frame must be discarded silently"
        );
        assert!(harness.state().displayed_observation.is_none());
        let followup: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(followup["op"], "jarvis.frame.get");
        assert_eq!(followup["params"]["observation_id"], "obs-3");
        assert!(
            input.try_recv().is_err(),
            "superseded intermediate obs-2 must never be requested"
        );

        output
            .send(frame_reply(followup["id"].as_str().unwrap(), "obs-3"))
            .unwrap();
        harness.run_steps(2);

        assert_eq!(
            harness
                .state()
                .displayed_observation
                .as_ref()
                .map(|o| o.observation_id.as_str()),
            Some("obs-3")
        );
        assert_eq!(
            harness.state().texture.as_ref().map(|(id, _)| id.as_str()),
            Some("obs-3")
        );
        assert!(harness.state().desired_frame.is_none());
        assert!(harness.state().error.is_empty());
    }

    #[test]
    fn frame_ui_keeps_previous_frame_and_shows_loading_indicator_while_pending() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.frame.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        app.records = vec![
            record_with_observation("act-1", Some("obs-1")),
            record_with_observation("act-2", Some("obs-2")),
            record_with_observation("act-3", None),
        ];
        app.total_records = 3;
        let mut harness = harness(app);
        harness.run_steps(2);

        harness
            .get_by_label("1 · Action · After · act-1 · Worker · epoch 3")
            .click();
        harness.run_steps(2);
        let first: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert!(harness.query_by_label("Sanitized native capture").is_some());
        assert!(harness.query_by_label("Loading capture obs-1…").is_some());

        output
            .send(frame_reply(first["id"].as_str().unwrap(), "obs-1"))
            .unwrap();
        harness.run_steps(2);
        assert!(harness.query_by_label("Loading capture obs-1…").is_none());
        assert_eq!(
            harness
                .state()
                .displayed_observation
                .as_ref()
                .map(|o| o.observation_id.as_str()),
            Some("obs-1")
        );

        // Selecting obs-2 keeps obs-1 visible while loading obs-2.
        harness
            .get_by_label("2 · Action · After · act-2 · Worker · epoch 3")
            .click();
        harness.run_steps(2);
        let _second: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(
            harness
                .state()
                .displayed_observation
                .as_ref()
                .map(|o| o.observation_id.as_str()),
            Some("obs-1")
        );
        assert_eq!(
            harness.state().texture.as_ref().map(|(id, _)| id.as_str()),
            Some("obs-1")
        );
        assert!(harness.query_by_label("Loading capture obs-2…").is_some());

        // Selecting a record with no observation clears the frame and loading indicator.
        harness
            .get_by_label("3 · Action · After · act-3 · Worker · epoch 3")
            .click();
        harness.run_steps(2);
        assert!(harness.state().displayed_observation.is_none());
        assert!(harness.state().texture.is_none());
        assert!(harness.state().desired_frame.is_none());
        assert!(harness.query_by_label("Loading capture obs-2…").is_none());
    }

    #[test]
    fn stale_same_run_frame_is_discarded_silently_and_abandoned_queue_is_cleared() {
        let (mut app, _input, _output) = app();
        app.run_id = "run-1".into();
        app.records = vec![
            record_with_observation("act-1", Some("obs-1")),
            record_with_observation("act-2", Some("obs-2")),
        ];
        app.selected_record = Some(1);
        let mut request = pending("jarvis.frame.get", "obs-1");
        request.run_binding = Some("run-1".into());
        let value = json!({
            "observation": {
                "observation_id": "obs-1",
                "epoch": 3,
                "complete": true,
                "window": {"pid": 1, "window_id": 2, "title": "Bank", "foreground": true},
                "nodes": [],
                "screenshot": {"mime_type": "image/png", "base64": "", "width": 2, "height": 2}
            }
        });
        assert!(app.apply_result(&request, value).is_ok());
        assert!(app.displayed_observation.is_none());
        assert!(app.error.is_empty());

        app.desired_frame = Some(("run-1".into(), "obs-2".into()));
        app.select_run("run-2".into());
        assert!(app.desired_frame.is_none());

        app.desired_frame = Some(("run-2".into(), "obs-3".into()));
        let mut stale = pending("jarvis.run.control", "run-2");
        stale.sent = Instant::now() - Duration::from_secs(31);
        app.pending.insert("hung".into(), stale);
        app.poll(&egui::Context::default());
        assert!(app.desired_frame.is_none());
    }

    #[test]
    fn visual_approval_inline_return_button_resets_to_latest_without_auto_approval() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.frame.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.run = Some(visual_snapshot());
        app.records = vec![record_with_observation("act-1", Some("obs-old"))];
        app.total_records = 1;
        app.selected_record = Some(0);
        let mut inflight = pending("jarvis.frame.get", "obs-earlier");
        inflight.run_binding = Some("run-1".into());
        app.pending.insert("inflight-frame".into(), inflight);
        app.desired_frame = Some(("run-1".into(), "obs-old".into()));
        let mut harness = harness(app);
        harness.run_steps(2);

        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Approve this action")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Return to latest capture")
            .click();
        harness.run_steps(2);

        assert!(harness.state().selected_record.is_none());
        assert!(harness.state().desired_frame.is_none());
        assert!(harness.state().displayed_observation.is_none());
        assert!(harness.state().texture.is_none());

        let sent: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(sent["op"], "jarvis.run.get");
        assert_eq!(sent["params"]["run_id"], "run-1");
        assert!(
            input.try_recv().is_err(),
            "returning to latest capture must not automatically approve"
        );

        let anchor = json!({"png_base64":"test-only-unrendered","sha256":"a".repeat(64),"width":8,"height":8,"frame_width":32,"frame_height":32,"window_width":32.0,"window_height":32.0,"scale":1.0,"search":{"x":0,"y":0,"width":16,"height":16},"click":{"x":4,"y":4}});
        output
            .send(Message::Reply {
                response: Response {
                    id: sent["id"].as_str().unwrap().into(),
                    ok: true,
                    result: Some(json!({
                        "run_id": "run-1",
                        "state": {
                            "run_id": "run-1",
                            "session_id": "desktop-1",
                            "epoch": 3,
                            "sequence": 14,
                            "phase": "awaiting_approval",
                            "step_index": 0,
                            "observation": {
                                "id": "obs-14",
                                "target_id": "visual-1",
                                "matches": 1,
                                "complete": true,
                                "actionable": true,
                                "visual": {
                                    "target_id": "visual-1",
                                    "anchor_sha256": "a".repeat(64),
                                    "frame_sha256": "b".repeat(64),
                                    "matched": {"x": 4, "y": 4, "width": 8, "height": 8},
                                    "screen_bounds": {"x": 4.0, "y": 4.0, "width": 8.0, "height": 8.0}
                                }
                            }
                        },
                        "finished": false,
                        "pending_action_id": "run-1:click",
                        "records": [],
                        "total_records": 1,
                        "capability": {
                            "schema_version": 1,
                            "id": "visual",
                            "revision": "1",
                            "description": "",
                            "parameters": null,
                            "steps": [{"id": "click", "kind": "click", "effect": "change", "target": "icon"}],
                            "targets": {"icon": {"visual": anchor}}
                        },
                        "observation": {
                            "observation_id": "obs-14",
                            "epoch": 3,
                            "complete": true,
                            "window": {"pid": 1, "window_id": 2, "title": "Bank", "foreground": true},
                            "nodes": [],
                            "screenshot": {"mime_type": "image/png", "base64": "", "width": 32, "height": 32}
                        }
                    })),
                    error: None,
                },
                frame: Some(crate::transport::Frame {
                    observation_id: "obs-14".into(),
                    image: egui::ColorImage::filled([32, 32], egui::Color32::GRAY),
                }),
                image_error: None,
            })
            .unwrap();
        harness.run_steps(2);

        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Approve this action")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Return to latest capture")
                .is_none()
        );
        assert!(
            input.try_recv().is_err(),
            "receiving latest capture must not auto-approve"
        );
    }

    #[test]
    fn diagnostics_checklist_renders_permissions_and_collapsed_json() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Diagnostics;
        app.apply_result(
            &pending("jarvis.doctor", ""),
            json!({
                "platform": "darwin",
                "architecture": "arm64",
                "binaries": {"broker": true, "bank": true, "verifier": true},
                "gusset": "not_linked",
                "gemini_configured": false,
                "qualification": "not_tested",
                "broker": {
                    "screen_recording": {"state": "denied"},
                    "accessibility": {"state": "denied"}
                },
                "future_additive_field": {"nested": true}
            }),
        )
        .unwrap();
        let harness = harness(app);
        assert!(
            harness
                .query_by_label("Permissions & Environment")
                .is_some()
        );
        assert!(harness.query_by_label("Screen Recording").is_some());
        assert!(harness.query_by_label("Accessibility").is_some());
        assert!(harness.query_by_label("Local Binaries").is_some());
        assert!(harness.query_by_label("Policy Engine").is_some());
        assert!(harness.query_by_label("Gemini Credential").is_some());
        assert!(harness.query_by_label("Qualification").is_some());
        assert!(harness.query_by_label("macOS arm64").is_some());
        assert!(harness.query_by_label("Not Linked").is_some());
        assert!(harness.query_by_label("Not Configured").is_some());
        assert!(harness.query_by_label("Not Tested").is_some());
        assert!(
            harness
                .query_by_label("Technical details (JSON) · 128 KiB preview limit")
                .is_some()
        );
        // Raw JSON must stay collapsed by default.
        assert!(
            harness
                .query_by_label_contains("future_additive_field")
                .is_none()
        );
    }

    #[test]
    fn unsupported_op_and_active_jobs_never_show_raw_rpc_names() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Diagnostics;
        assert!(!app.request("jarvis.evidence.verify", json!({}), ""));
        assert!(!app.error.contains("jarvis."));
        assert!(app.error.contains("Evidence verification"));
        app.error.clear();
        app.resolve_job(
            pending("jarvis.doctor", ""),
            json!({"job_id":"job-1","status":"pending"}),
        )
        .unwrap();
        let harness = harness(app);
        assert!(
            harness
                .query_all_by_label("Diagnostics check · pending")
                .next()
                .is_some()
        );
        assert!(harness.query_by_label_contains("jarvis.doctor").is_none());
    }

    #[test]
    fn catalog_discovery_evidence_and_trace_render_structured_views() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Catalog;
        app.apply_result(
            &pending("jarvis.catalog.history", "balance"),
            json!({
                "history": [{
                    "id": "balance",
                    "revision": "rev-3",
                    "sha256": "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
                    "promoted_at": "2026-09-09T12:00:00Z",
                    "promoted_by": "",
                    "extra_field": 1
                }]
            }),
        )
        .unwrap();
        let mut harness = harness(app);
        assert!(harness.query_by_label("rev-3").is_some());
        assert!(harness.query_by_label("Operator").is_some());
        assert!(harness.query_by_label("abcdef123456").is_some());

        harness.state_mut().tab = Tab::Discovery;
        harness
            .state_mut()
            .apply_result(
                &pending("jarvis.discovery.get", "disc-1"),
                json!({
                    "run_id": "disc-1",
                    "finished": true,
                    "state": {"phase": "completed", "epoch": 2, "step_index": 3},
                    "capability": {"id": "balance", "revision": "rev-4", "description": "Check member balance"}
                }),
            )
            .unwrap();
        harness.run_steps(3);
        assert!(harness.query_by_label("Discovery status").is_some());
        assert!(harness.query_by_label("Completed").is_some());
        assert!(
            harness
                .query_by_label("Published capability: balance / rev-4")
                .is_some()
        );

        harness.state_mut().tab = Tab::Evidence;
        harness.state_mut().run_id = "run-1".into();
        harness
            .state_mut()
            .apply_result(
                &pending("jarvis.evidence.verify", "run-1"),
                json!({
                    "ok": true,
                    "evidence_schema_version": 1,
                    "verdict": "passed",
                    "run_id": "run-1",
                    "contract_sha256": "1111111111112222",
                    "bundle_sha256": "3333333333334444",
                    "criteria": [{"id": "balance_matches", "required": true, "verdict": "passed", "reason": "exact match"}],
                    "issues": null
                }),
            )
            .unwrap();
        harness
            .state_mut()
            .apply_result(
                &pending("jarvis.trace.load", ""),
                json!({
                    "initial": {"phase": "admitted", "epoch": 1, "sequence": 0, "step_index": 0},
                    "state": {"phase": "completed", "epoch": 1, "sequence": 4, "step_index": 2},
                    "events": [{"kind": "observed"}]
                }),
            )
            .unwrap();
        harness
            .state_mut()
            .apply_result(
                &pending("jarvis.trace.replay", ""),
                json!({
                    "state": {"phase": "completed", "epoch": 1, "sequence": 4, "step_index": 2}
                }),
            )
            .unwrap();
        harness.run_steps(3);
        assert!(harness.query_by_label("Acceptance verdict").is_some());
        assert!(harness.query_by_label("balance_matches").is_some());
        assert!(harness.query_by_label("Replay state comparison").is_some());
        assert!(harness.query_all_by_label("Match").count() >= 4);
    }

    #[test]
    fn unexpected_backend_payload_falls_back_to_partial_summary_and_keeps_raw_json() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Diagnostics;
        app.apply_result(&pending("jarvis.doctor", ""), json!(["unexpected-array"]))
            .unwrap();
        assert!(app.doctor.value().unwrap().parsed.is_none());
        let harness = harness(app);
        assert!(harness.query_by_label("Partial summary").is_some());
        assert!(
            harness
                .query_by_label("Technical details (JSON) · 128 KiB preview limit")
                .is_some()
        );
    }

    #[test]
    fn run_tab_never_shows_raw_snake_case_phases_or_timeline_tokens() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        app.apply_result(
            &pending("jarvis.run.list", ""),
            json!({
                "runs": [{
                    "run_id": "run-1",
                    "started_at": "2026-09-09T00:00:00Z",
                    "state": {"session_id": "desktop-1", "epoch": 3, "phase": "awaiting_approval"},
                    "finished": false,
                    "evidence_dir": "evidence/run-1"
                }],
                "total_runs": 1,
                "truncated": false,
                "desktop_owner": "run-1"
            }),
        )
        .unwrap();
        app.apply_result(
            &pending("jarvis.run.get", "run-1"),
            json!({
                "run_id": "run-1",
                "state": {
                    "run_id": "run-1",
                    "session_id": "desktop-1",
                    "epoch": 3,
                    "sequence": 15,
                    "phase": "outcome_unknown",
                    "capability_sha256": "abc",
                    "step_index": 0
                },
                "finished": true,
                "total_records": 1,
                "records": [{
                    "kind": "control_refused",
                    "stage": "outcome_reconciliation",
                    "action_id": "run-1:confirm",
                    "actor": "model_recovery",
                    "epoch": 3,
                    "reason": "Action already fenced"
                }]
            }),
        )
        .unwrap();
        app.selected_record = Some(0);
        let harness = harness(app);
        assert!(
            harness
                .query_by_label_contains("awaiting_approval")
                .is_none()
        );
        assert!(harness.query_by_label_contains("outcome_unknown").is_none());
        assert!(harness.query_by_label_contains("control_refused").is_none());
        assert!(harness.query_by_label_contains("model_recovery").is_none());
        assert!(
            harness
                .query_all_by_label_contains("Awaiting approval")
                .next()
                .is_some()
        );
        assert!(
            harness
                .query_all_by_label_contains("Outcome unknown")
                .next()
                .is_some()
        );
        assert!(harness.query_by_label("Control refused").is_some());
        assert!(harness.query_by_label("Assisted recovery").is_some());
    }

    #[test]
    fn from_launch_with_invalid_paths_enters_unconfigured_mode_with_exact_error() {
        let app = Workbench::from_launch(
            vec!["--backend".into(), "/definitely/missing/jarvis".into()],
            Some(PathBuf::from("/ambiguous/jarvis-workbench")),
        );
        assert_eq!(app.generation, 0);
        assert!(!app.is_connected());
        assert_eq!(app.tab, Tab::Diagnostics);
        assert_eq!(app.backend_path_input, "/definitely/missing/jarvis");
        assert!(
            matches!(app.lifecycle, BackendLifecycle::Unconfigured { ref reason } if !reason.is_empty()),
            "expected Unconfigured lifecycle"
        );
        assert!(app.error.contains("Invalid --backend path"));
        let harness = harness(app);
        assert!(harness.query_by_label("Launch & backend paths").is_some());
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Launch backend")
                .is_some()
        );
    }

    #[test]
    fn reconnect_increments_generation_stops_stale_polling_and_preserves_interrupted_run() {
        let (mut app, _old_input, old_output) = app();
        assert_eq!(app.generation, 1);
        app.run_id = "run-4821".into();
        let mut active = snapshot();
        active.run_id = "run-4821".into();
        active.state.run_id = "run-4821".into();
        active.evidence_dir = "/tmp/jarvis/evidence/run-4821".into();
        app.run = Some(active);
        app.discovery_id = "disc-99".into();
        app.discovery_finished = false;
        app.next_poll = Instant::now();

        old_output
            .send(Message::Disconnected {
                reason: "Backend closed its response stream.".into(),
                exit_code: Some(1),
            })
            .unwrap();
        app.poll(&egui::Context::default());
        assert!(matches!(
            app.lifecycle,
            BackendLifecycle::Disconnected {
                exit_code: Some(1),
                ..
            }
        ));
        assert_eq!(
            app.interrupted_run,
            Some(InterruptedRun {
                run_id: "run-4821".into(),
                evidence_dir: "/tmp/jarvis/evidence/run-4821".into(),
            })
        );

        let (new_backend, new_input, _new_output) = Backend::test_pair();
        app.attach_new_backend(
            new_backend,
            PathBuf::from("unused-test-backend"),
            PathBuf::from("/test-root"),
        );
        assert_eq!(app.generation, 2);
        assert!(app.run_id.is_empty());
        assert!(app.run.is_none());
        assert!(app.discovery_id.is_empty());
        assert!(app.discovery_finished);
        assert_eq!(
            app.interrupted_run,
            Some(InterruptedRun {
                run_id: "run-4821".into(),
                evidence_dir: "/tmp/jarvis/evidence/run-4821".into(),
            })
        );

        // Drain hello, mark connected, and trigger immediate poll.
        let hello: Value = serde_json::from_slice(&new_input.try_recv().unwrap()).unwrap();
        assert_eq!(hello["op"], "hello");
        app.pending.clear();
        let current = std::mem::replace(
            &mut app.lifecycle,
            BackendLifecycle::Unconfigured {
                reason: String::new(),
            },
        );
        app.lifecycle = match current {
            BackendLifecycle::Connecting { backend } => BackendLifecycle::Connected { backend },
            other => other,
        };
        app.ops.insert("jarvis.run.get".into());
        app.ops.insert("jarvis.discovery.get".into());
        app.next_poll = Instant::now() - Duration::from_secs(1);
        app.poll(&egui::Context::default());

        assert!(
            new_input.try_recv().is_err(),
            "stale run_id and discovery_id must never be polled after reconnect"
        );

        // Verify Interrupted run banner Inspect evidence and Clear actions.
        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            harness
                .query_by_label("Interrupted run (run-4821)")
                .is_some()
        );
        harness
            .get_by_role_and_label(Role::Button, "Inspect evidence")
            .click();
        harness.run_steps(2);
        assert_eq!(harness.state().tab, Tab::Evidence);
        assert!(
            new_input.try_recv().is_err(),
            "inspecting interrupted evidence must never send jarvis.run.get"
        );
        harness.get_by_role_and_label(Role::Button, "Clear").click();
        harness.run_steps(2);
        assert!(harness.state().interrupted_run.is_none());
    }

    #[test]
    fn notice_stays_visible_with_error_and_dismiss_or_open_logs_sends_no_backend_request() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Catalog;
        app.notice = "Connected · native runs require explicit invocation and approval".into();
        app.error = "Transient backend warning".into();
        app.stderr
            .push_raw_line("FATAL: crash with GEMINI_API_KEY=AIzaSyHiddenKey1234567890");

        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            harness
                .query_by_label("Connected · native runs require explicit invocation and approval")
                .is_some(),
            "notice must stay visible alongside error banner"
        );
        assert!(
            harness
                .query_by_label("Transient backend warning")
                .is_some()
        );

        harness
            .get_by_role_and_label(Role::Button, "Open logs")
            .click();
        harness.run_steps(2);
        assert!(harness.state().logs_open);
        assert_eq!(harness.state().log_source, LogSource::Stderr);
        assert!(
            harness
                .query_by_label("FATAL: crash with GEMINI_API_KEY=[REDACTED]")
                .is_some()
        );
        assert!(
            harness
                .query_by_label("AIzaSyHiddenKey1234567890")
                .is_none()
        );

        harness
            .get_by_role_and_label(Role::Button, "Dismiss")
            .click();
        harness.run_steps(2);
        assert!(harness.state().error.is_empty());
        assert!(
            input.try_recv().is_err(),
            "dismissing error or opening logs must not send any backend request"
        );
    }

    #[cfg(unix)]
    #[test]
    fn expanding_logs_drawer_loads_durable_logs_without_blocking() {
        use std::os::unix::fs::PermissionsExt;

        let dir = std::env::temp_dir().join(format!(
            "jarvis-workbench-durable-logs-test-{}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        let script = dir.join("fake-jarvis-logs.sh");
        std::fs::write(
            &script,
            "#!/bin/sh\nif [ \"$1\" = \"logs\" ]; then\n  echo '{\"dir\":\"/tmp/logs\",\"enabled\":true,\"files\":[],\"tail\":{\"stem\":\"jarvis\",\"lines\":[\"2026-12-09T00:00:01Z INFO [serve] session started\",\"2026-12-09T00:00:02Z WARN [stderr] ready\"]}}'\n  exit 0\nfi\nexit 1\n",
        )
        .unwrap();
        let mut perms = std::fs::metadata(&script).unwrap().permissions();
        perms.set_mode(0o755);
        std::fs::set_permissions(&script, perms).unwrap();

        let (mut app, _input, _output) = app();
        app.tab = Tab::Catalog;
        app.backend_path = script.clone();
        app.backend_path_input = script.display().to_string();

        let mut harness = harness(app);
        harness.run_steps(2);
        harness
            .get_by_role_and_label(Role::Button, "Expand")
            .click();
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            harness.run_steps(1);
            if !harness.state().durable_log_loading && !harness.state().durable_logs.is_empty() {
                break;
            }
            std::thread::sleep(Duration::from_millis(20));
        }
        assert!(harness.state().logs_open);
        assert_eq!(harness.state().durable_log_dir, "/tmp/logs");
        assert_eq!(harness.state().durable_logs.len(), 2);
        assert!(
            harness
                .query_by_label("2026-12-09T00:00:01Z INFO [serve] session started")
                .is_some()
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    fn loaded_editor_app() -> (Workbench, Receiver<Vec<u8>>, SyncSender<Message>) {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.capability.read".into());
        app.ops.insert("jarvis.catalog.history".into());
        app.ops.insert("jarvis.anchor.create".into());
        let source = include_str!("../../../../examples/balance.json");
        app.tab = Tab::Editor;
        app.session.load_baseline(source.into());
        app.compiled_source = source.into();
        app.capability_path = "examples/balance.json".into();
        app.compiled_path = app.capability_path.clone();
        app.contract_path = "scenarios/balance-m1001.contract.json".into();
        app.digest = "compiled-digest".into();
        app.capability = Some(serde_json::from_str(source).unwrap());
        app.inputs = vec![Input {
            parameter: Parameter {
                name: "member_id".into(),
                kind: "string".into(),
                sensitive: true,
            },
            text: "M-9999".into(),
            currency: "USD".into(),
            boolean: false,
        }];
        (app, input, output)
    }

    fn set_revision(harness: &mut Harness<'static, Workbench>, value: &str) {
        let (target_node, target_tree) = harness
            .get_by_role_and_label(Role::TextInput, "Revision")
            .accesskit_node()
            .locate();
        harness.event(egui::Event::AccessKitActionRequest(
            egui::accesskit::ActionRequest {
                action: egui::accesskit::Action::SetValue,
                target_node,
                target_tree,
                data: Some(egui::accesskit::ActionData::Value(value.into())),
            },
        ));
        harness.run_steps(3);
    }

    #[test]
    fn dirty_guard_blocks_catalog_and_example_loads_until_discard_and_resets_history_on_read() {
        let (mut app, input, _output) = loaded_editor_app();
        app.entries.push(crate::model::Entry {
            id: "sub".into(),
            revision: "1".into(),
            description: "Create subaccount".into(),
            sha256: "abc".into(),
            path: "examples/create-subaccount.json".into(),
            promoted: false,
        });
        let baseline = app.session.baseline.clone();
        let edited = baseline.replace("\"1\"", "\"2\"");
        app.session
            .record_form_edit(baseline.clone(), String::new(), false, edited.clone());
        app.tab = Tab::Catalog;
        let mut harness = harness(app);
        harness.run_steps(3);

        // Selecting a catalog row only requests read-only history; Edit capability is guarded.
        harness.get_by_label("sub / 1").click();
        harness.run_steps(3);
        let history_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(history_req["op"], "jarvis.catalog.history");
        assert!(input.try_recv().is_err());
        harness
            .get_by_role_and_label(Role::Button, "Edit capability")
            .click();
        harness.run_steps(3);
        assert!(input.try_recv().is_err());
        assert!(harness.query_by_label("Cancel").is_some());
        assert!(harness.query_by_label("Discard changes").is_some());
        assert!(harness.state().tab == Tab::Catalog);
        assert_eq!(harness.state().capability_path, "examples/balance.json");
        assert_eq!(
            harness.state().contract_path,
            "scenarios/balance-m1001.contract.json"
        );
        assert_eq!(harness.state().inputs[0].text, "M-9999");

        // Canceling keeps all state intact.
        harness
            .get_by_role_and_label(Role::Button, "Cancel")
            .click();
        harness.run_steps(3);
        assert!(harness.query_by_label("Discard changes").is_none());
        assert!(input.try_recv().is_err());
        assert!(harness.state().tab == Tab::Catalog);
        assert_eq!(harness.state().session.source, edited);
        assert_eq!(harness.state().session.baseline, baseline);
        assert_eq!(harness.state().capability_path, "examples/balance.json");
        assert_eq!(
            harness.state().contract_path,
            "scenarios/balance-m1001.contract.json"
        );
        assert_eq!(harness.state().inputs[0].text, "M-9999");

        // Clicking Load subaccount example also opens modal without mutating state.
        harness
            .get_by_role_and_label(Role::Button, "Load subaccount example")
            .click();
        harness.run_steps(3);
        assert!(input.try_recv().is_err());
        assert_eq!(
            harness.state().contract_path,
            "scenarios/balance-m1001.contract.json"
        );
        assert_eq!(harness.state().inputs.len(), 1);

        // Confirming Discard changes dispatches jarvis.capability.read and updates fields.
        harness
            .get_by_role_and_label(Role::Button, "Discard changes")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.capability.read");
        assert_eq!(request["params"]["path"], "examples/create-subaccount.json");
        assert!(harness.state().tab == Tab::Editor);
        assert_eq!(
            harness.state().contract_path,
            "scenarios/subaccount.contract.json"
        );
        assert_eq!(harness.state().inputs.len(), 2);

        // Confirmed jarvis.capability.read resets undo/redo stacks and baseline.
        let sub_source = include_str!("../../../../examples/create-subaccount.json");
        let cap: Value = serde_json::from_str(sub_source).unwrap();
        harness
            .state_mut()
            .apply_result(
                &pending("jarvis.capability.read", "examples/create-subaccount.json"),
                json!({
                    "capability": cap,
                    "digest": "new-digest",
                    "source": sub_source
                }),
            )
            .unwrap();
        assert!(!harness.state().session.is_dirty());
        assert!(!harness.state().session.can_undo());
        assert!(!harness.state().session.can_redo());
    }

    #[test]
    fn dirty_guard_blocks_editor_load_and_discovery_review_until_discard() {
        let (mut app, input, _output) = loaded_editor_app();
        let baseline = app.session.baseline.clone();
        let edited = baseline.replace("\"1\"", "\"2\"");
        app.session
            .record_form_edit(baseline, String::new(), false, edited);
        app.entries.push(crate::model::Entry {
            id: "disc".into(),
            revision: "3".into(),
            description: "Discovered".into(),
            sha256: "def".into(),
            path: "examples/create-subaccount.json".into(),
            promoted: false,
        });
        app.discovery = AsyncResult::Loaded(Payload::from_value(
            json!({"capability": {"id": "disc", "revision": "3"}}),
        ));
        let mut harness = harness(app);
        harness.run_steps(3);

        // Editor Load capability is guarded.
        harness
            .get_by_role_and_label(Role::Button, "Load capability")
            .click();
        harness.run_steps(3);
        assert!(input.try_recv().is_err());
        assert!(harness.query_by_label("Discard changes").is_some());
        harness
            .get_by_role_and_label(Role::Button, "Cancel")
            .click();
        harness.run_steps(3);
        assert!(input.try_recv().is_err());

        // Discovery review is guarded.
        harness.state_mut().tab = Tab::Discovery;
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Review discovered revision in editor")
            .click();
        harness.run_steps(3);
        assert!(input.try_recv().is_err());
        assert!(harness.state().tab == Tab::Discovery);
        assert_eq!(harness.state().capability_path, "examples/balance.json");

        harness
            .get_by_role_and_label(Role::Button, "Discard changes")
            .click();
        harness.run_steps(3);
        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.capability.read");
        assert_eq!(request["params"]["path"], "examples/create-subaccount.json");
        assert!(harness.state().tab == Tab::Editor);
    }

    #[test]
    fn dirty_guard_intercepts_window_close_with_cancel_close_command() {
        let (mut app, _input, _output) = loaded_editor_app();
        let baseline = app.session.baseline.clone();
        let edited = baseline.replace("\"1\"", "\"2\"");
        app.session
            .record_form_edit(baseline, String::new(), false, edited);
        let mut harness = harness(app);
        harness.run_steps(2);

        harness
            .input_mut()
            .viewports
            .entry(egui::ViewportId::ROOT)
            .or_default()
            .events
            .push(egui::ViewportEvent::Close);
        harness.step();
        let commands = harness
            .output()
            .viewport_output
            .get(&egui::ViewportId::ROOT)
            .map(|v| v.commands.clone())
            .unwrap_or_default();
        assert!(
            commands.contains(&egui::ViewportCommand::CancelClose),
            "dirty window close must emit CancelClose"
        );
        harness.run_steps(2);
        assert!(harness.query_by_label("Discard changes").is_some());

        // Cancel dismisses modal and keeps allow_close false.
        harness
            .get_by_role_and_label(Role::Button, "Cancel")
            .click();
        harness.run_steps(2);
        assert!(!harness.state().allow_close);
        assert!(harness.query_by_label("Discard changes").is_none());

        // Request close again and confirm discard.
        harness
            .input_mut()
            .viewports
            .entry(egui::ViewportId::ROOT)
            .or_default()
            .events
            .push(egui::ViewportEvent::Close);
        harness.run_steps(2);
        harness
            .get_by_role_and_label(Role::Button, "Discard changes")
            .click();
        harness.step();
        let close_commands = harness
            .output()
            .viewport_output
            .get(&egui::ViewportId::ROOT)
            .map(|v| v.commands.clone())
            .unwrap_or_default();
        assert!(harness.state().allow_close);
        assert!(
            close_commands.contains(&egui::ViewportCommand::Close),
            "confirming discard on close must emit Close"
        );
    }

    #[test]
    fn dirty_indicators_show_in_nav_and_header_and_clear_on_revert() {
        let (app, _input, _output) = loaded_editor_app();
        let mut harness = harness(app);
        harness.run_steps(3);

        assert!(harness.query_by_label("Editor").is_some());
        assert!(harness.query_by_label("Editor •").is_none());
        assert!(harness.query_by_label("Unsaved changes").is_none());

        set_revision(&mut harness, "2");
        assert!(harness.query_by_label("Editor •").is_some());
        assert!(harness.query_by_label("Unsaved changes").is_some());

        harness
            .get_by_role_and_label(Role::Button, "Revert to baseline")
            .click();
        harness.run_steps(3);
        assert!(!harness.state().session.is_dirty());
        assert!(harness.query_by_label("Editor").is_some());
        assert!(harness.query_by_label("Editor •").is_none());
        assert!(harness.query_by_label("Unsaved changes").is_none());

        // Revert itself is undoable.
        harness.get_by_role_and_label(Role::Button, "Undo").click();
        harness.run_steps(3);
        assert!(harness.state().session.is_dirty());
        assert!(harness.query_by_label("Editor •").is_some());
        assert!(harness.query_by_label("Unsaved changes").is_some());
    }

    #[test]
    fn undo_redo_across_forms_anchor_and_shortcuts() {
        let (mut app, _input, _output) = loaded_editor_app();
        app.run_id = "run-1".into();
        let mut harness = harness(app);
        harness.run_steps(3);

        // 1. Structured form edit.
        set_revision(&mut harness, "2");
        assert!(harness.state().session.source.contains("\"2\""));
        assert!(harness.state().session.can_undo());

        // 2. Visual anchor insertion.
        let mut req = pending("jarvis.anchor.create", "visual_btn");
        req.source = Some(harness.state().session.source.clone());
        req.run_binding = Some("run-1".into());
        let anchor_value = json!({
            "visual": {
                "png_base64": "test-png",
                "sha256": "a".repeat(64),
                "width": 16,
                "height": 16,
                "frame_width": 64,
                "frame_height": 64,
                "window_width": 64.0,
                "window_height": 64.0,
                "scale": 1.0,
                "search": {"x": 0, "y": 0, "width": 32, "height": 32},
                "click": {"x": 8, "y": 8}
            }
        });
        harness
            .state_mut()
            .apply_result(&req, anchor_value)
            .unwrap();
        harness.run_steps(2);
        assert!(harness.state().session.source.contains("visual_btn"));

        // 3. Ctrl+Z undoes anchor insertion.
        harness.key_press_modifiers(egui::Modifiers::CTRL, egui::Key::Z);
        harness.run_steps(2);
        assert!(!harness.state().session.source.contains("visual_btn"));
        assert!(harness.state().session.source.contains("\"2\""));

        // 4. Ctrl+Z again undoes form edit back to baseline.
        harness.key_press_modifiers(egui::Modifiers::CTRL, egui::Key::Z);
        harness.run_steps(2);
        assert!(!harness.state().session.is_dirty());

        // 5. Ctrl+Shift+Z redoes form edit.
        harness.key_press_modifiers(egui::Modifiers::CTRL | egui::Modifiers::SHIFT, egui::Key::Z);
        harness.run_steps(2);
        assert!(harness.state().session.source.contains("\"2\""));

        // 6. Ctrl+Y redoes anchor insertion.
        harness.key_press_modifiers(egui::Modifiers::CTRL, egui::Key::Y);
        harness.run_steps(2);
        assert!(harness.state().session.source.contains("visual_btn"));

        // 7. Toolbar Undo / Redo buttons work identically.
        harness.get_by_role_and_label(Role::Button, "Undo").click();
        harness.run_steps(2);
        assert!(!harness.state().session.source.contains("visual_btn"));
        harness.get_by_role_and_label(Role::Button, "Redo").click();
        harness.run_steps(2);
        assert!(harness.state().session.source.contains("visual_btn"));
    }

    #[test]
    fn raw_json_edits_resync_forms_without_certifying_and_preserve_on_syntax_error() {
        let (app, _input, _output) = loaded_editor_app();
        let mut harness = Harness::builder()
            .with_size(egui::vec2(1280.0, 2000.0))
            .build_ui_state(|ui, app| app.draw(ui), app);
        harness.state_mut().editor_mode = EditorMode::RawJson;
        harness.run_steps(3);
        assert!(harness.state().current_compilation());

        // Focus Capability JSON and paste valid edited JSON.
        harness
            .get_by_role_and_label(Role::MultilineTextInput, "Capability JSON")
            .click();
        harness.run_steps(2);
        let valid_edit = harness
            .state()
            .session
            .source
            .replace("\"revision\": \"1\"", "\"revision\": \"5\"");
        harness.key_press_modifiers(egui::Modifiers::COMMAND, egui::Key::A);
        harness.event(egui::Event::Paste(valid_edit));
        harness.run_steps(3);

        assert!(harness.state().session.editor.is_some());
        assert!(!harness.state().session.forms_stale);
        assert!(!harness.state().current_compilation());
        assert!(
            harness
                .state()
                .session
                .editor
                .as_ref()
                .unwrap()
                .source()
                .unwrap()
                .contains("\"5\"")
        );

        // Flush coalescing batch so the next invalid edit is a separate undo step.
        harness.state_mut().session.flush_raw_edit();

        // Introduce invalid JSON syntax while keeping focus on Capability JSON.
        harness.event(egui::Event::Text("{broken".into()));
        harness.run_steps(3);
        assert!(
            harness.state().session.editor.is_some(),
            "temporarily invalid raw JSON must not wipe last valid Document"
        );
        assert!(harness.state().session.forms_stale);
        assert!(!harness.state().current_compilation());
        assert!(
            harness
                .query_by_label("Structured forms are out of sync with raw JSON. Fix the JSON syntax error or undo to resume form editing.")
                .is_some()
        );

        // Ctrl+Z while Capability JSON has focus uses unified stack and resyncs forms.
        harness.key_press_modifiers(egui::Modifiers::CTRL, egui::Key::Z);
        harness.run_steps(3);
        assert!(!harness.state().session.forms_stale);
        assert!(harness.state().session.editor.is_some());
        assert!(harness.state().session.editor_error.is_empty());
        assert!(!harness.state().current_compilation());
    }

    fn load_compiled_balance(app: &mut Workbench) {
        let source = include_str!("../../../../examples/balance.json");
        app.session.load_baseline(source.into());
        app.compiled_source = source.into();
        app.capability_path = "examples/balance.json".into();
        app.compiled_path = app.capability_path.clone();
        app.digest = "compiled-balance-digest".into();
        app.capability = Some(serde_json::from_str(source).unwrap());
        app.session.editor = Some(Document::from_compiled_source(source).unwrap());
        app.inputs = vec![Input {
            parameter: Parameter {
                name: "member_id".into(),
                kind: "string".into(),
                sensitive: true,
            },
            text: "M-1001".into(),
            currency: "USD".into(),
            boolean: false,
        }];
    }

    fn sample_entries() -> Vec<Entry> {
        vec![
            Entry {
                id: "balance".into(),
                revision: "1".into(),
                sha256: "aaa111".into(),
                path: "examples/balance.json".into(),
                promoted: true,
                description: "Read member balance".into(),
            },
            Entry {
                id: "subaccount".into(),
                revision: "2".into(),
                sha256: "bbb222".into(),
                path: "examples/create-subaccount.json".into(),
                promoted: false,
                description: "Create a subaccount".into(),
            },
        ]
    }

    #[test]
    fn navigation_rail_exposes_all_lifecycle_tabs() {
        let (app, _, _) = app();
        let mut harness = harness(app);
        harness.run_steps(2);
        for label in [
            "Catalog",
            "Editor",
            "Inputs",
            "Run & takeover",
            "Go bindings",
            "Discovery",
            "Diagnostics",
            "Evidence & replay",
        ] {
            assert!(
                harness.query_by_label(label).is_some(),
                "expected navigation tab {label}"
            );
        }
        assert!(harness.query_by_label("Editor & invocation").is_none());
    }

    #[test]
    fn catalog_master_detail_stays_in_catalog_and_routes_on_explicit_action() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.catalog.history".into());
        app.ops.insert("jarvis.capability.read".into());
        app.entries = sample_entries();
        app.tab = Tab::Catalog;
        let mut harness = harness(app);
        harness.run_steps(2);

        harness.get_by_label("balance / 1").click();
        harness.run_steps(2);
        assert_eq!(harness.state().tab, Tab::Catalog);
        let history_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(history_req["op"], "jarvis.catalog.history");
        assert_eq!(history_req["params"]["id"], "balance");
        assert!(
            input.try_recv().is_err(),
            "selecting a catalog row should only request history, not read capability"
        );

        output
            .send(Message::Reply {
                response: Response {
                    id: history_req["id"].as_str().unwrap().into(),
                    ok: true,
                    result: Some(json!({"history":[{"id":"balance","revision":"1","sha256":"abc","promoted_at":"","promoted_by":""}]})),
                    error: None,
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(2);
        assert!(harness.query_by_label("Promotion history").is_some());
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Edit capability")
                .is_some()
        );
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Launch run")
                .is_some()
        );
        assert!(
            harness
                .query_all_by_role_and_label(Role::Button, "Go bindings")
                .any(|node| node.accesskit_node().toggled().is_none())
        );

        for (button_label, expected_tab) in [
            ("Edit capability", Tab::Editor),
            ("Launch run", Tab::Run),
            ("Go bindings", Tab::Bindings),
        ] {
            harness.state_mut().tab = Tab::Catalog;
            harness.state_mut().pending.clear();
            harness.run_steps(2);
            let button = harness
                .query_all_by_role_and_label(Role::Button, button_label)
                .find(|node| node.accesskit_node().toggled().is_none())
                .unwrap_or_else(|| panic!("expected detail action button {button_label}"));
            button.click();
            harness.run_steps(2);
            assert_eq!(harness.state().tab, expected_tab);
            let read_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
            assert_eq!(read_req["op"], "jarvis.capability.read");
            assert_eq!(read_req["params"]["path"], "examples/balance.json");
            let history_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
            assert_eq!(history_req["op"], "jarvis.catalog.history");
            assert_eq!(history_req["params"]["id"], "balance");
        }
    }

    #[test]
    fn editor_mode_toggle_switches_views_without_invocation_or_codegen() {
        let (mut app, _, _) = app();
        app.tab = Tab::Editor;
        load_compiled_balance(&mut app);
        let mut harness = harness(app);
        harness.run_steps(2);

        assert_eq!(harness.state().editor_mode, EditorMode::Structured);
        assert!(
            harness
                .query_by_role_and_label(Role::TextInput, "Revision")
                .is_some()
        );
        assert!(harness.query_by_label("Capability JSON").is_none());
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Start native run")
                .is_none()
        );
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Generate Go binding")
                .is_none()
        );

        harness.get_by_label("Raw JSON").click();
        harness.run_steps(2);
        assert_eq!(harness.state().editor_mode, EditorMode::RawJson);
        assert!(harness.query_by_label("Capability JSON").is_some());
        assert!(
            harness
                .query_by_role_and_label(Role::TextInput, "Revision")
                .is_none()
        );
    }

    #[test]
    fn run_tab_launches_native_run_and_auto_collapses_when_active() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.run.start".into());
        app.tab = Tab::Run;
        let mut harness = harness(app);
        harness.run_steps(2);

        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Start native run")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Go to Editor")
            .click();
        harness.run_steps(2);
        assert_eq!(harness.state().tab, Tab::Editor);

        load_compiled_balance(harness.state_mut());
        harness.state_mut().contract_path = "scenarios/balance-m1001.contract.json".into();
        harness.state_mut().tab = Tab::Run;
        harness.run_steps(2);

        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Start native run")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Start native run")
            .click();
        harness.run_steps(2);

        let start_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(start_req["op"], "jarvis.run.start");
        assert_eq!(
            start_req["params"]["capability_path"],
            "examples/balance.json"
        );
        assert_eq!(
            start_req["params"]["contract_path"],
            "scenarios/balance-m1001.contract.json"
        );

        output
            .send(Message::Reply {
                response: Response {
                    id: start_req["id"].as_str().unwrap().into(),
                    ok: true,
                    result: Some(json!({"run_id": "run-1"})),
                    error: None,
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Start native run")
                .is_none(),
            "New run launcher should auto-collapse once a run is active"
        );

        harness.state_mut().run = Some(snapshot());
        harness.state_mut().snapshot_valid = true;
        harness.run_steps(2);
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Approve this action")
                .is_some()
        );
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Start native run")
                .is_none()
        );

        let mut finished = snapshot();
        finished.finished = true;
        finished.state.phase = "completed".into();
        harness.state_mut().run = Some(finished);
        harness.run_steps(2);
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Start native run")
                .is_some(),
            "New run launcher should re-open when the run finishes"
        );
    }

    #[test]
    fn bindings_tab_guides_uncompiled_users_and_generates_go_source() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.codegen".into());
        app.tab = Tab::Bindings;
        let mut harness = harness(app);
        harness.run_steps(2);

        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Generate Go binding")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Go to Editor")
            .click();
        harness.run_steps(2);
        assert_eq!(harness.state().tab, Tab::Editor);

        load_compiled_balance(harness.state_mut());
        harness.state_mut().package_name = "bankclient".into();
        harness.state_mut().tab = Tab::Bindings;
        harness.run_steps(2);

        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Generate Go binding")
                .accesskit_node()
                .is_disabled()
        );
        harness
            .get_by_role_and_label(Role::Button, "Generate Go binding")
            .click();
        harness.run_steps(2);

        let codegen_req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(codegen_req["op"], "jarvis.codegen");
        assert_eq!(
            codegen_req["params"]["capability_path"],
            "examples/balance.json"
        );
        assert_eq!(codegen_req["params"]["package_name"], "bankclient");

        output
            .send(Message::Reply {
                response: Response {
                    id: codegen_req["id"].as_str().unwrap().into(),
                    ok: true,
                    result: Some(json!({"source": "package bankclient\n"})),
                    error: None,
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(2);
        assert!(
            harness
                .query_by_role_and_label(Role::Button, "Copy generated source")
                .is_some()
        );
        assert_eq!(harness.state().generated, "package bankclient\n");
    }

    #[test]
    fn minimum_viewport_960x720_renders_updated_tabs_cleanly() {
        let (mut app, _, _) = app();
        app.entries = sample_entries();
        app.selected_catalog = Some(("balance".into(), "1".into()));
        app.history = AsyncResult::Loaded(Payload::from_value(
            json!({"history":[{"id":"balance","revision":"1","sha256":"abc","promoted_at":"","promoted_by":""}]}),
        ));
        load_compiled_balance(&mut app);
        app.contract_path = "scenarios/balance-m1001.contract.json".into();
        let mut harness = Harness::builder()
            .with_size(egui::vec2(960.0, 720.0))
            .build_ui_state(|ui, app| app.draw(ui), app);

        for (tab, expected_button) in [
            (Tab::Catalog, "Edit capability"),
            (Tab::Editor, "Compile"),
            (Tab::Run, "Start native run"),
            (Tab::Bindings, "Generate Go binding"),
        ] {
            harness.state_mut().tab = tab;
            harness.run_steps(2);
            assert!(
                harness
                    .query_by_role_and_label(Role::Button, expected_button)
                    .is_some(),
                "expected button {expected_button} on {tab:?} at 960x720"
            );
        }
    }

    #[test]
    fn raw_json_mode_keeps_capability_json_anchored_during_edits() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Editor;
        load_compiled_balance(&mut app);

        let mut harness = harness(app);
        harness.run_steps(3);
        harness.get_by_label("Raw JSON").click();
        harness.run_steps(3);
        assert_eq!(harness.state().editor_mode, EditorMode::RawJson);

        let before = harness
            .get_by_role_and_label(Role::MultilineTextInput, "Capability JSON")
            .accesskit_node()
            .raw_bounds()
            .expect("Capability JSON editor should have bounds");
        harness
            .get_by_role_and_label(Role::MultilineTextInput, "Capability JSON")
            .click();
        harness.run_steps(2);
        harness.event(egui::Event::Text(" ".into()));
        harness.run_steps(3);
        let after = harness
            .get_by_role_and_label(Role::MultilineTextInput, "Capability JSON")
            .accesskit_node()
            .raw_bounds()
            .expect("Capability JSON editor should still have bounds");
        assert_eq!(
            before.y0, after.y0,
            "typing in Raw JSON must not shift Capability JSON vertically"
        );
        assert_eq!(before.y1, after.y1);
    }

    #[test]
    fn doctor_and_evidence_loading_states_preserve_previous_output_until_completion() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.doctor".into());
        app.ops.insert("jarvis.evidence.verify".into());
        app.tab = Tab::Diagnostics;
        app.doctor =
            AsyncResult::Loaded(Payload::from_value(json!({"qualification":"prior_doctor"})));

        let mut harness = harness(app);
        harness.run_steps(2);
        harness
            .get_by_role_and_label(Role::Button, "Re-check")
            .click();
        harness.run_steps(3);

        let request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(request["op"], "jarvis.doctor");
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Running doctor…")
                .accesskit_node()
                .is_disabled()
        );
        assert!(harness.state().doctor.is_loading());
        assert_eq!(
            harness.state().doctor.value().unwrap().raw["qualification"],
            "prior_doctor"
        );

        output
            .send(Message::Reply {
                response: Response {
                    id: request["id"].as_str().unwrap().into(),
                    ok: true,
                    result: Some(json!({"job_id":"doc-1","status":"pending"})),
                    error: None,
                },
                frame: None,
                image_error: None,
            })
            .unwrap();
        harness.run_steps(3);
        assert!(harness.state().doctor.is_loading());
        assert_eq!(
            harness.state().doctor.value().unwrap().raw["qualification"],
            "prior_doctor"
        );

        let resolved = harness
            .state_mut()
            .resolve_job(
                pending("jarvis.job.get", "doc-1"),
                json!({"job_id":"doc-1","operation":"jarvis.doctor","status":"succeeded","result":{"qualification":"fresh_doctor"}}),
            )
            .unwrap()
            .unwrap();
        harness
            .state_mut()
            .apply_result(&resolved.0, resolved.1)
            .unwrap();
        harness.run_steps(3);
        assert_eq!(
            harness.state().doctor.loaded().unwrap().raw["qualification"],
            "fresh_doctor"
        );

        let mut finished_run = snapshot();
        finished_run.finished = true;
        {
            let state = harness.state_mut();
            state.tab = Tab::Evidence;
            state.run_id = "run-1".into();
            state.run = Some(finished_run);
            state.evidence =
                AsyncResult::Loaded(Payload::from_value(json!({"verdict":"prior_verdict"})));
        }
        harness.run_steps(3);
        harness
            .get_by_role_and_label(Role::Button, "Verify recorded evidence")
            .click();
        harness.run_steps(3);
        let ev_request: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(ev_request["op"], "jarvis.evidence.verify");
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Verifying recorded evidence…")
                .accesskit_node()
                .is_disabled()
        );
        assert_eq!(
            harness.state().evidence.value().unwrap().raw["verdict"],
            "prior_verdict"
        );
    }

    #[test]
    fn disconnect_fails_loading_results_instead_of_spinning_forever() {
        let (mut app, _input, _output) = app();
        app.ops.insert("jarvis.doctor".into());
        assert!(app.request("jarvis.doctor", json!({}), ""));
        assert!(app.doctor.is_loading());
        app.disconnect("Backend stopped.".into(), None);
        assert!(matches!(app.doctor, AsyncResult::Failed { .. }));
    }

    #[test]
    fn guarded_action_buttons_disable_while_pending_and_prevent_double_click_errors() {
        let all_ops = [
            "jarvis.catalog.list",
            "jarvis.capability.read",
            "jarvis.capability.compile",
            "jarvis.catalog.promote",
            "jarvis.codegen",
            "jarvis.doctor",
            "jarvis.evidence.verify",
            "jarvis.evidence.export",
            "jarvis.trace.load",
            "jarvis.trace.replay",
        ];
        let cases: &[(Tab, &str, &str, &str)] = &[
            (
                Tab::Catalog,
                "Refresh catalog",
                "Refreshing catalog…",
                "jarvis.catalog.list",
            ),
            (
                Tab::Editor,
                "Load capability",
                "Loading capability…",
                "jarvis.capability.read",
            ),
            (
                Tab::Editor,
                "Compile",
                "Compiling…",
                "jarvis.capability.compile",
            ),
            (
                Tab::Editor,
                "Compile & register revision",
                "Compiling & registering…",
                "jarvis.capability.compile",
            ),
            (
                Tab::Editor,
                "Promote revision",
                "Promoting revision…",
                "jarvis.catalog.promote",
            ),
            (
                Tab::Bindings,
                "Generate Go binding",
                "Generating Go binding…",
                "jarvis.codegen",
            ),
            (
                Tab::Diagnostics,
                "Run doctor",
                "Running doctor…",
                "jarvis.doctor",
            ),
            (
                Tab::Evidence,
                "Verify recorded evidence",
                "Verifying recorded evidence…",
                "jarvis.evidence.verify",
            ),
            (
                Tab::Evidence,
                "Export evidence bundle",
                "Exporting evidence bundle…",
                "jarvis.evidence.export",
            ),
            (
                Tab::Evidence,
                "Load offline trace",
                "Loading offline trace…",
                "jarvis.trace.load",
            ),
            (
                Tab::Evidence,
                "Replay trace & compare final state",
                "Replaying trace…",
                "jarvis.trace.replay",
            ),
        ];

        for &(tab, label, busy_label, expected_op) in cases {
            let (mut app, input, _output) = app();
            for op in all_ops {
                app.ops.insert(op.into());
            }
            app.tab = tab;
            load_compiled_balance(&mut app);
            let mut finished_run = snapshot();
            finished_run.finished = true;
            app.run_id = "run-1".into();
            app.run = Some(finished_run);
            app.export_path = "/tmp/evidence.zip".into();
            app.trace_path = "/tmp/trace.json".into();

            let mut harness = harness(app);
            // egui 0.37+ lays the capability editor out taller, which pushes the Compile
            // buttons below a 900px window where a pointer click cannot reach them.
            harness.set_size(egui::vec2(1280.0, 1400.0));
            harness.run_steps(2);
            harness.get_by_role_and_label(Role::Button, label).click();
            harness.run_steps(3);

            let sent: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
            assert_eq!(sent["op"], expected_op, "button {label} sent wrong op");
            assert!(
                harness
                    .get_by_role_and_label(Role::Button, busy_label)
                    .accesskit_node()
                    .is_disabled(),
                "button {label} should be disabled while {expected_op} is pending"
            );
            harness
                .get_by_role_and_label(Role::Button, busy_label)
                .click();
            harness.run_steps(3);
            assert!(
                input.try_recv().is_err(),
                "double-clicking {label} must not send a duplicate request"
            );
            assert!(
                harness.state().error.is_empty(),
                "double-clicking {label} must not produce a queue-error banner: {}",
                harness.state().error
            );
        }
    }

    #[test]
    fn adaptive_repaint_schedules_100ms_only_for_pending_and_uses_earliest_poll_deadline() {
        let (mut app, _input, _output) = app();
        let now = Instant::now();
        app.next_poll = now + Duration::from_millis(600);
        app.next_list_poll = now + Duration::from_secs(1);

        assert_eq!(app.next_repaint_delay(now), None);

        app.ops.insert("jarvis.run.list".into());
        assert_eq!(app.next_repaint_delay(now), Some(Duration::from_secs(1)));

        app.run_id = "run-1".into();
        app.run = Some(snapshot());
        assert_eq!(
            app.next_repaint_delay(now),
            Some(Duration::from_millis(600))
        );

        app.resolve_job(
            pending("jarvis.doctor", ""),
            json!({"job_id":"job-1","status":"pending"}),
        )
        .unwrap();
        app.jobs.get_mut("job-1").unwrap().next_poll = now + Duration::from_millis(250);
        assert_eq!(
            app.next_repaint_delay(now),
            Some(Duration::from_millis(250))
        );

        app.pending
            .insert("req-1".into(), pending("jarvis.doctor", ""));
        assert_eq!(
            app.next_repaint_delay(now),
            Some(Duration::from_millis(100))
        );

        app.pending.clear();
        app.disconnect("stopped".into(), Some(1));
        assert_eq!(app.next_repaint_delay(now), None);
    }

    fn compiled_registered_app() -> (Workbench, Receiver<Vec<u8>>, SyncSender<Message>) {
        let (mut app, input, output) = app();
        let source = include_str!("../../../../examples/balance.json");
        app.tab = Tab::Run;
        app.session.load_baseline(source.into());
        app.compiled_source = source.into();
        app.capability_path = "examples/balance.json".into();
        app.compiled_path = app.capability_path.clone();
        app.contract_path = "scenarios/balance-m1001.contract.json".into();
        app.digest = "compiled-digest".into();
        app.capability = Some(serde_json::from_str(source).unwrap());
        (app, input, output)
    }

    #[test]
    fn editor_unregistered_compiled_edit_explains_registration_blocker_for_promote_run_and_codegen()
    {
        let (mut app, input, _output) = compiled_registered_app();
        app.contract_path.clear();
        let mut edited: Value = serde_json::from_str(&app.session.source).unwrap();
        edited["revision"] = json!("2");
        app.session.source = serde_json::to_string_pretty(&edited).unwrap();
        let mut request = pending("jarvis.capability.compile", "");
        request.source = Some(app.session.source.clone());
        app.apply_result(
            &request,
            json!({
                "capability": edited,
                "digest": "new-digest",
            }),
        )
        .unwrap();
        assert!(app.current_compilation());
        assert!(app.capability_path.is_empty());

        let mut harness = harness(app);
        for (tab, button, hint) in [
            (
                Tab::Editor,
                "Promote revision",
                "Promote revision blocked: register the compiled revision first.",
            ),
            (
                Tab::Run,
                "Start native run",
                "Blocked: register the compiled revision and provide an acceptance contract path.",
            ),
            (
                Tab::Bindings,
                "Generate Go binding",
                "Blocked: register the compiled revision first.",
            ),
        ] {
            harness.state_mut().tab = tab;
            harness.run_steps(3);
            assert!(
                harness
                    .get_by_role_and_label(Role::Button, button)
                    .accesskit_node()
                    .is_disabled(),
                "{button} must be disabled when revision is unregistered"
            );
            assert!(
                harness.query_by_label(hint).is_some(),
                "expected hint `{hint}` on {button}"
            );
        }
        assert!(
            input.try_recv().is_err(),
            "rendering prerequisite hints must not dispatch any backend request"
        );
    }

    type GateCase = (&'static str, fn(&mut Workbench), &'static str);

    #[test]
    fn start_native_run_explains_launcher_preconditions_and_stays_synchronized() {
        let cases: [GateCase; 5] = [
            (
                "uncompiled source",
                |app| app.session.source.push('\n'),
                "Blocked: compile the current capability source.",
            ),
            (
                "unregistered revision",
                |app| {
                    app.capability_path.clear();
                    app.compiled_path.clear();
                },
                "Blocked: register the compiled revision.",
            ),
            (
                "missing contract path",
                |app| app.contract_path.clear(),
                "Blocked: provide an acceptance contract path.",
            ),
            (
                "active desktop owner",
                |app| app.run_list.desktop_owner = "run-other".into(),
                "Blocked: wait for the active desktop session to release input.",
            ),
            (
                "active discovery",
                |app| app.discovery_finished = false,
                "Blocked: wait for the active discovery session to finish.",
            ),
        ];

        let (app_ready, _input, _output) = compiled_registered_app();
        let ready_harness = harness(app_ready);
        assert!(
            !ready_harness
                .get_by_role_and_label(Role::Button, "Start native run")
                .accesskit_node()
                .is_disabled()
        );

        for (name, mutate, expected_hint) in cases {
            let (mut app, input, _output) = compiled_registered_app();
            mutate(&mut app);
            let harness = harness(app);
            assert!(
                harness
                    .get_by_role_and_label(Role::Button, "Start native run")
                    .accesskit_node()
                    .is_disabled(),
                "Start native run must be disabled for case: {name}"
            );
            assert!(
                harness.query_all_by_label(expected_hint).next().is_some(),
                "expected hint `{expected_hint}` for case: {name}"
            );
            assert!(input.try_recv().is_err());
        }

        let (mut app, input, _output) = compiled_registered_app();
        app.pending
            .insert("in-flight".into(), pending("jarvis.run.start", ""));
        let harness = harness(app);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Starting native run…")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            harness
                .query_by_label("Blocked: wait for the pending run launch request to finish.")
                .is_some()
        );
        assert!(input.try_recv().is_err());
    }

    #[test]
    fn assisted_recovery_explains_opt_in_prior_run_and_in_flight_blockers() {
        let cases: [GateCase; 4] = [
            (
                "opt-in unchecked",
                |app| app.run_assisted = false,
                "Blocked: enable assisted recovery before starting this run.",
            ),
            (
                "assistance already ran",
                |app| {
                    app.run_assisted = true;
                    app.run.as_mut().unwrap().assistance = "completed".into();
                },
                "Blocked: assisted recovery already ran for this session.",
            ),
            (
                "assistance currently running",
                |app| {
                    app.run_assisted = true;
                    app.run.as_mut().unwrap().assistance = "running".into();
                },
                "Blocked: wait for assisted recovery to finish.",
            ),
            (
                "assistance request in flight",
                |app| {
                    app.run_assisted = true;
                    app.pending
                        .insert("assist-1".into(), pending("jarvis.run.assist", "run-1"));
                },
                "Blocked: wait for the in-flight request to finish.",
            ),
        ];

        for (name, mutate, expected_hint) in cases {
            let (mut app, _input, _output) = app();
            app.tab = Tab::Run;
            app.run_id = "run-1".into();
            let mut run = snapshot();
            run.state.phase = "paused".into();
            app.run = Some(run);
            mutate(&mut app);
            let harness = harness(app);
            assert!(
                harness
                    .get_by_role_and_label(Role::Button, "Request one assisted recovery")
                    .accesskit_node()
                    .is_disabled(),
                "assisted recovery must be disabled for case: {name}"
            );
            assert!(
                harness.query_by_label(expected_hint).is_some(),
                "expected hint `{expected_hint}` for case: {name}"
            );
        }
    }

    #[test]
    fn paused_takeover_filters_targets_shows_badges_and_clears_incompatible_selection() {
        let (mut app, input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-1".into();
        let mut run: RunSnapshot = serde_json::from_value(json!({
            "run_id": "run-1",
            "state": {
                "run_id": "run-1",
                "session_id": "desktop-1",
                "epoch": 3,
                "sequence": 14,
                "phase": "paused",
                "capability_sha256": "abc",
                "step_index": 0,
                "observation": {"id": "obs-14", "target_id": "", "matches": 0, "complete": true, "actionable": true}
            },
            "finished": false,
            "records": [],
            "observation": {
                "observation_id": "obs-14",
                "epoch": 3,
                "complete": true,
                "window": {"pid": 1, "window_id": 2, "title": "Bank", "foreground": true},
                "nodes": [
                    {"id": "btn-submit", "role": "button", "name": "Submit", "value": null, "enabled": true, "editable": false, "actions": ["press"]},
                    {"id": "lbl-readonly", "role": "text_field", "name": "Balance", "value": "$10", "enabled": true, "editable": false, "actions": ["set_value"]},
                    {"id": "inp-member", "role": "text_field", "name": "Member ID", "value": "", "enabled": true, "editable": true, "actions": ["press", "set_value"]},
                    {"id": "btn-disabled", "role": "button", "name": "Locked", "value": null, "enabled": false, "editable": false, "actions": ["press"]}
                ],
                "screenshot": {"mime_type": "image/png", "base64": "", "width": 32, "height": 32}
            }
        }))
        .unwrap();
        app.run = Some(run.clone());
        let mut harness = harness(app);

        // Initially no node is selected under Press control.
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Apply this human action")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            harness
                .query_by_label("Blocked: select a compatible target control.")
                .is_some()
        );

        // Open ComboBox under Press control and verify only press-compatible enabled nodes appear with badges.
        harness
            .get_by_role_and_label(Role::ComboBox, "Human action target")
            .click();
        harness.run_steps(3);
        assert!(
            harness
                .query_by_label("button: Submit (btn-submit) [press]")
                .is_some()
        );
        assert!(
            harness
                .query_by_label("text_field: Member ID (inp-member) [press] [editable]")
                .is_some()
        );
        assert!(harness.query_by_label_contains("lbl-readonly").is_none());
        assert!(harness.query_by_label_contains("btn-disabled").is_none());

        // Select Submit button -> Apply button becomes enabled.
        harness
            .get_by_label("button: Submit (btn-submit) [press]")
            .click();
        harness.run_steps(3);
        assert_eq!(harness.state().selected_node, "btn-submit");
        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Apply this human action")
                .accesskit_node()
                .is_disabled()
        );

        // Switch to Set value -> incompatible button selection is cleared and Apply disables.
        harness.get_by_label("Set value").click();
        harness.run_steps(3);
        assert!(harness.state().selected_node.is_empty());
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Apply this human action")
                .accesskit_node()
                .is_disabled()
        );

        // Open ComboBox under Set value -> only editable set_value node appears.
        harness
            .get_by_role_and_label(Role::ComboBox, "Human action target")
            .click();
        harness.run_steps(3);
        assert!(
            harness
                .query_by_label("text_field: Member ID (inp-member) [press] [editable]")
                .is_some()
        );
        assert!(harness.query_by_label_contains("btn-submit").is_none());
        assert!(harness.query_by_label_contains("lbl-readonly").is_none());

        // When no editable controls exist in the capture, Apply stays disabled with a specific explanation.
        Arc::make_mut(run.observation.as_mut().unwrap())
            .nodes
            .retain(|n| n.id == "btn-submit");
        harness.state_mut().run = Some(run);
        harness.run_steps(3);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Apply this human action")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            harness
                .query_by_label(
                    "Blocked: no editable controls in this capture support setting a value."
                )
                .is_some()
        );
        harness
            .get_by_role_and_label(Role::Button, "Apply this human action")
            .click();
        harness.run_steps(3);
        assert!(input.try_recv().is_err());
        assert!(harness.state().error.is_empty());
    }

    #[test]
    fn discovery_and_evidence_gates_show_inline_hints_and_stay_synchronized() {
        // Discovery tab checks.
        let (mut app, _input, _output) = app();
        app.tab = Tab::Discovery;
        let mut harness = harness(app);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Start discovery")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            harness
                .query_by_label(
                    "Blocked: configure the Gemini credential and enter a discovery task description."
                )
                .is_some()
        );

        harness.state_mut().ops.insert("jarvis.doctor".into());
        harness
            .state_mut()
            .apply_result(&pending("jarvis.doctor", ""), sample_diagnostic(true, true))
            .unwrap();
        harness.run_steps(3);
        assert!(
            harness
                .query_by_label("Blocked: enter a discovery task description.")
                .is_some()
        );

        harness.state_mut().discovery_task = "Find member balance".into();
        harness.state_mut().discovery_finished = false;
        harness.state_mut().run = Some(snapshot());
        harness.run_steps(3);
        assert!(
            harness
                .get_by_role_and_label(Role::Button, "Start discovery")
                .accesskit_node()
                .is_disabled()
        );
        assert!(
            harness
                .query_by_label(
                    "Blocked: wait for the current discovery session to finish and wait for the active run to finish."
                )
                .is_some()
        );

        harness.state_mut().discovery_finished = true;
        harness.state_mut().run = None;
        harness.run_steps(3);
        assert!(
            !harness
                .get_by_role_and_label(Role::Button, "Start discovery")
                .accesskit_node()
                .is_disabled()
        );

        // Evidence tab checks.
        harness.state_mut().tab = Tab::Evidence;
        harness.run_steps(3);
        for button in [
            "Verify recorded evidence",
            "Export evidence bundle",
            "Replay trace & compare final state",
        ] {
            assert!(
                harness
                    .get_by_role_and_label(Role::Button, button)
                    .accesskit_node()
                    .is_disabled(),
                "{button} must be disabled without prerequisites"
            );
        }
        assert!(
            harness
                .query_by_label("Blocked: select a finished run first.")
                .is_some()
        );
        assert!(
            harness
                .query_by_label(
                    "Blocked: select a finished run first and enter an export path ending in .zip."
                )
                .is_some()
        );
        assert!(
            harness
                .query_by_label(
                    "Blocked: compile a capability in the Editor tab, register the compiled capability in the Editor tab, and enter an offline trace path."
                )
                .is_some()
        );

        // Unfinished run + non-.zip export path.
        harness.state_mut().run_id = "run-1".into();
        harness.state_mut().run = Some(snapshot());
        harness.state_mut().export_path = "/tmp/evidence.tar".into();
        harness.run_steps(3);
        assert!(
            harness
                .query_by_label("Blocked: wait for the selected run to finish.")
                .is_some()
        );
        assert!(
            harness
                .query_by_label(
                    "Blocked: wait for the selected run to finish and use a .zip file suffix for the export path."
                )
                .is_some()
        );

        // Satisfy all Evidence tab prerequisites.
        let source = include_str!("../../../../examples/balance.json");
        let state = harness.state_mut();
        state.run.as_mut().unwrap().finished = true;
        state.export_path = "/tmp/evidence.zip".into();
        state.session.source = source.into();
        state.compiled_source = source.into();
        state.capability_path = "examples/balance.json".into();
        state.compiled_path = state.capability_path.clone();
        state.digest = "compiled-digest".into();
        state.capability = Some(serde_json::from_str(source).unwrap());
        state.trace_path = "/tmp/trace.json".into();
        harness.run_steps(3);
        for button in [
            "Verify recorded evidence",
            "Export evidence bundle",
            "Replay trace & compare final state",
        ] {
            assert!(
                !harness
                    .get_by_role_and_label(Role::Button, button)
                    .accesskit_node()
                    .is_disabled(),
                "{button} must be enabled once prerequisites are met"
            );
        }
    }

    #[test]
    fn run_poll_sends_known_observation_id_skips_redundant_texture_upload_and_restores_on_reset() {
        let (mut app, input, _output) = app();
        let ctx = egui::Context::default();
        app.ops.insert("jarvis.run.get".into());
        app.run_id = "run-1".into();

        // Initial poll omits known_observation_id because no texture is cached.
        app.next_poll = Instant::now();
        app.poll(&ctx);
        let req1: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req1["op"], "jarvis.run.get");
        assert!(req1["params"].get("known_observation_id").is_none());

        let run_reply_json = |run_id: &str, obs_id: &str, seq: u64| {
            json!({
                "run_id": run_id,
                "state": {
                    "run_id": run_id,
                    "session_id": "desktop-1",
                    "epoch": 1,
                    "sequence": seq,
                    "phase": "observing",
                    "observation": {"id": obs_id, "complete": true}
                },
                "finished": false,
                "records": [],
                "total_records": 0,
                "observation": {
                    "observation_id": obs_id,
                    "epoch": 1,
                    "complete": true,
                    "window": {"pid": 1, "window_id": 1, "title": "Bank", "foreground": true},
                    "nodes": [],
                    "screenshot": {"mime_type": "image/png", "base64": "", "width": 2, "height": 2}
                }
            })
        };
        let make_frame = |obs_id: &str| crate::transport::Frame {
            observation_id: obs_id.into(),
            image: egui::ColorImage::filled([2, 2], egui::Color32::WHITE),
        };

        // First reply loads the texture for obs-1.
        app.reply(
            &ctx,
            Response {
                id: req1["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(run_reply_json("run-1", "obs-1", 1)),
                error: None,
            },
            Some(make_frame("obs-1")),
            None,
        );
        let first_tex_id = app
            .texture
            .as_ref()
            .map(|(id, handle)| {
                assert_eq!(id, "obs-1");
                handle.id()
            })
            .expect("texture should be loaded after initial reply");

        // Second poll includes known_observation_id = "obs-1".
        app.next_poll = Instant::now();
        app.poll(&ctx);
        let req2: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req2["op"], "jarvis.run.get");
        assert_eq!(req2["params"]["known_observation_id"], "obs-1");

        // Even if a reply arrives with a decoded frame for the same obs-1,
        // context.load_texture must be skipped (texture handle ID stays identical).
        app.reply(
            &ctx,
            Response {
                id: req2["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(run_reply_json("run-1", "obs-1", 2)),
                error: None,
            },
            Some(make_frame("obs-1")),
            None,
        );
        let second_tex_id = app.texture.as_ref().unwrap().1.id();
        assert_eq!(
            first_tex_id, second_tex_id,
            "unchanged observation_id must reuse cached texture without calling load_texture"
        );

        // Selecting a timeline record omits known_observation_id.
        app.selected_record = Some(0);
        assert!(
            app.run_get_params()
                .unwrap()
                .get("known_observation_id")
                .is_none()
        );

        // Clicking "Show latest captured frame" clears texture, omits known_observation_id,
        // and restores the texture on the resulting reply.
        app.show_latest_frame();
        assert!(app.texture.is_none());
        let req3: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req3["op"], "jarvis.run.get");
        assert!(req3["params"].get("known_observation_id").is_none());
        app.reply(
            &ctx,
            Response {
                id: req3["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(run_reply_json("run-1", "obs-1", 3)),
                error: None,
            },
            Some(make_frame("obs-1")),
            None,
        );
        assert_eq!(
            app.texture.as_ref().map(|(id, _)| id.as_str()),
            Some("obs-1")
        );

        // Switching runs via select_run clears texture, omits known_observation_id,
        // and loads the new run's texture.
        app.select_run("run-2".into());
        assert!(app.texture.is_none());
        app.poll(&ctx);
        let req4: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req4["op"], "jarvis.run.get");
        assert_eq!(req4["params"]["run_id"], "run-2");
        assert!(req4["params"].get("known_observation_id").is_none());
        app.reply(
            &ctx,
            Response {
                id: req4["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(run_reply_json("run-2", "obs-2", 1)),
                error: None,
            },
            Some(make_frame("obs-2")),
            None,
        );
        assert_eq!(
            app.texture.as_ref().map(|(id, _)| id.as_str()),
            Some("obs-2")
        );
    }

    #[test]
    fn discovery_poll_uses_cursor_omits_screenshot_merges_records_and_renders_metadata() {
        let (mut app, input, _output) = app();
        let ctx = egui::Context::default();
        app.ops.insert("jarvis.discovery.get".into());
        app.ops.insert("jarvis.catalog.list".into());
        app.discovery_id = "disc-1".into();
        app.discovery_finished = false;

        // First discovery poll sends cursor_records: 0 and omit_screenshot: true.
        app.next_poll = Instant::now();
        app.poll(&ctx);
        let req1: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req1["op"], "jarvis.discovery.get");
        assert_eq!(req1["params"]["run_id"], "disc-1");
        assert_eq!(req1["params"]["cursor_records"], 0);
        assert_eq!(req1["params"]["omit_screenshot"], true);

        let rec = |idx: usize| {
            json!({
                "kind": "observation",
                "stage": "observe",
                "action_id": format!("act-{idx}"),
                "actor": "automation",
                "epoch": 1
            })
        };

        // First reply carries 2 records plus a huge base64 screenshot that must be stripped.
        let huge_b64 = "A".repeat(200 * 1024);
        app.reply(
            &ctx,
            Response {
                id: req1["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(json!({
                    "run_id": "disc-1",
                    "finished": false,
                    "state": {"phase": "discovering", "epoch": 1, "step_index": 1},
                    "records": [rec(0), rec(1)],
                    "total_records": 2,
                    "observation": {
                        "observation_id": "disc-obs-1",
                        "epoch": 1,
                        "complete": true,
                        "window": {"pid": 1, "window_id": 1, "title": "Bank", "foreground": true},
                        "nodes": [],
                        "screenshot": {"mime_type": "image/png", "base64": huge_b64, "width": 1600, "height": 1200}
                    }
                })),
                error: None,
            },
            None,
            None,
        );

        // Second discovery poll advances cursor_records to 2 and still sends omit_screenshot: true.
        app.next_poll = Instant::now();
        app.poll(&ctx);
        let req2: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req2["op"], "jarvis.discovery.get");
        assert_eq!(req2["params"]["cursor_records"], 2);
        assert_eq!(req2["params"]["omit_screenshot"], true);

        // Second reply returns only the newly appended record (index 2).
        app.reply(
            &ctx,
            Response {
                id: req2["id"].as_str().unwrap().into(),
                ok: true,
                result: Some(json!({
                    "run_id": "disc-1",
                    "finished": true,
                    "state": {"phase": "completed", "epoch": 1, "step_index": 2},
                    "records": [rec(2)],
                    "total_records": 3,
                    "observation": {
                        "observation_id": "disc-obs-2",
                        "epoch": 1,
                        "complete": true,
                        "window": {"pid": 1, "window_id": 1, "title": "Bank", "foreground": true},
                        "nodes": [],
                        "screenshot": {"mime_type": "image/png", "base64": "", "width": 1600, "height": 1200}
                    }
                })),
                error: None,
            },
            None,
            None,
        );

        let payload = app.discovery.value().expect("discovery payload stored");
        assert!(payload.parse_error.is_none());
        let parsed = payload.parsed.as_ref().expect("discovery status parsed");
        assert_eq!(parsed.records.len(), 3);
        assert_eq!(parsed.total_records, 3);
        assert_eq!(
            payload.raw["records"].as_array().map(Vec::len),
            Some(3),
            "merged discovery JSON must retain all 3 records"
        );
        assert!(
            payload.raw["observation"]["screenshot"]
                .get("base64")
                .is_none(),
            "discovery JSON must strip observation.screenshot.base64"
        );
        // Pretty-printed JSON must stay well under json_view's 128 KiB preview cap.
        let pretty = serde_json::to_string_pretty(&payload.raw).unwrap();
        assert!(pretty.len() < 128 * 1024);
        assert!(pretty.contains("disc-obs-2"));
        assert!(pretty.contains("act-0"));
        assert!(pretty.contains("act-2"));
    }

    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    enum MockDialogKind {
        PickFile,
        PickFolder,
        SaveFile,
    }

    #[derive(Clone, Debug, PartialEq, Eq)]
    struct RecordedDialogCall {
        kind: MockDialogKind,
        title: &'static str,
        filters: &'static [crate::dialog::FileFilter],
    }

    struct PendingDialogState {
        result: Option<Option<PathBuf>>,
        waker: Option<std::task::Waker>,
    }

    struct PendingDialogHandle {
        state: std::sync::Arc<std::sync::Mutex<PendingDialogState>>,
    }

    impl PendingDialogHandle {
        fn new() -> (Self, crate::dialog::DialogFuture) {
            let state = std::sync::Arc::new(std::sync::Mutex::new(PendingDialogState {
                result: None,
                waker: None,
            }));
            let future_state = std::sync::Arc::clone(&state);
            let future = Box::pin(std::future::poll_fn(move |cx| {
                let mut guard = future_state.lock().unwrap();
                if let Some(value) = guard.result.take() {
                    std::task::Poll::Ready(value)
                } else {
                    guard.waker = Some(cx.waker().clone());
                    std::task::Poll::Pending
                }
            }));
            (Self { state }, future)
        }

        fn resolve(&self, path: Option<PathBuf>) {
            let waker = {
                let mut guard = self.state.lock().unwrap();
                guard.result = Some(path);
                guard.waker.take()
            };
            if let Some(waker) = waker {
                waker.wake();
            }
        }
    }

    struct MockDialogRunner {
        calls: std::sync::Arc<std::sync::Mutex<Vec<RecordedDialogCall>>>,
        responses: std::cell::RefCell<std::collections::VecDeque<crate::dialog::DialogFuture>>,
    }

    impl MockDialogRunner {
        fn new(
            responses: Vec<crate::dialog::DialogFuture>,
        ) -> (
            Self,
            std::sync::Arc<std::sync::Mutex<Vec<RecordedDialogCall>>>,
        ) {
            let calls = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
            let runner = Self {
                calls: std::sync::Arc::clone(&calls),
                responses: std::cell::RefCell::new(responses.into()),
            };
            (runner, calls)
        }

        fn ready(path: Option<&str>) -> crate::dialog::DialogFuture {
            let value = path.map(PathBuf::from);
            Box::pin(async move { value })
        }

        fn record(
            &self,
            kind: MockDialogKind,
            request: crate::dialog::DialogRequest,
        ) -> crate::dialog::DialogFuture {
            self.calls.lock().unwrap().push(RecordedDialogCall {
                kind,
                title: request.title,
                filters: request.filters,
            });
            self.responses
                .borrow_mut()
                .pop_front()
                .expect("mock dialog response queued")
        }
    }

    impl crate::dialog::DialogRunner for MockDialogRunner {
        fn pick_file(&self, request: crate::dialog::DialogRequest) -> crate::dialog::DialogFuture {
            self.record(MockDialogKind::PickFile, request)
        }

        fn pick_folder(
            &self,
            request: crate::dialog::DialogRequest,
        ) -> crate::dialog::DialogFuture {
            self.record(MockDialogKind::PickFolder, request)
        }

        fn save_file(&self, request: crate::dialog::DialogRequest) -> crate::dialog::DialogFuture {
            self.record(MockDialogKind::SaveFile, request)
        }
    }

    #[test]
    fn launch_paths_browse_buttons_populate_backend_binary_and_workspace_root() {
        let (mut app, _input, _output) = app();
        app.lifecycle = BackendLifecycle::Unconfigured {
            reason: "configure paths".into(),
        };
        app.tab = Tab::Diagnostics;
        let (runner, calls) = MockDialogRunner::new(vec![
            MockDialogRunner::ready(Some("/opt/jarvis/bin/jarvis")),
            MockDialogRunner::ready(Some("/srv/jarvis-workspace")),
        ]);
        app.set_dialog_runner(Box::new(runner));

        let mut harness = harness(app);
        harness.run_steps(2);
        let browse_buttons: Vec<_> = harness.get_all_by_label("Browse…").collect();
        assert_eq!(browse_buttons.len(), 2);
        browse_buttons[0].click();
        harness.run_steps(2);
        assert_eq!(harness.state().backend_path_input, "/opt/jarvis/bin/jarvis");

        let browse_buttons: Vec<_> = harness.get_all_by_label("Browse…").collect();
        browse_buttons[1].click();
        harness.run_steps(2);
        assert_eq!(harness.state().root_path_input, "/srv/jarvis-workspace");

        let recorded = calls.lock().unwrap();
        assert_eq!(recorded.len(), 2);
        assert_eq!(recorded[0].kind, MockDialogKind::PickFile);
        assert_eq!(recorded[1].kind, MockDialogKind::PickFolder);
    }

    #[test]
    fn editor_and_run_browse_buttons_populate_capability_and_contract_paths() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Editor;
        let (runner, calls) = MockDialogRunner::new(vec![
            MockDialogRunner::ready(Some("/tmp/capabilities/balance.json")),
            MockDialogRunner::ready(Some("/tmp/contracts/acceptance.json")),
        ]);
        app.set_dialog_runner(Box::new(runner));

        let mut harness = harness(app);
        harness.run_steps(2);
        harness.get_by_label("Browse…").click();
        harness.run_steps(2);
        assert_eq!(
            harness.state().capability_path,
            "/tmp/capabilities/balance.json"
        );

        harness.state_mut().tab = Tab::Run;
        harness.run_steps(2);
        harness.get_by_label("Browse…").click();
        harness.run_steps(2);
        assert_eq!(
            harness.state().contract_path,
            "/tmp/contracts/acceptance.json"
        );

        let recorded = calls.lock().unwrap();
        assert_eq!(recorded.len(), 2);
        assert_eq!(recorded[0].kind, MockDialogKind::PickFile);
        assert_eq!(recorded[0].filters, super::CAPABILITY_JSON_FILTERS);
        assert_eq!(recorded[1].kind, MockDialogKind::PickFile);
        assert_eq!(recorded[1].filters, super::CONTRACT_JSON_FILTERS);
    }

    #[test]
    fn evidence_save_as_keeps_uppercase_zip_extension() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Evidence;
        let (runner, _calls) =
            MockDialogRunner::new(vec![MockDialogRunner::ready(Some("/tmp/FOO.ZIP"))]);
        app.set_dialog_runner(Box::new(runner));

        let mut harness = harness(app);
        harness.run_steps(2);
        harness.get_by_label("Save as…").click();
        harness.run_steps(2);
        assert_eq!(harness.state().export_path, "/tmp/FOO.ZIP");
    }

    #[test]
    fn evidence_save_as_appends_zip_suffix_and_trace_browse_populates_trace_path() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Evidence;
        let (runner, calls) = MockDialogRunner::new(vec![
            MockDialogRunner::ready(Some("/tmp/evidence-bundle")),
            MockDialogRunner::ready(Some("/tmp/already.zip")),
            MockDialogRunner::ready(Some("/tmp/recorded-trace.zip")),
        ]);
        app.set_dialog_runner(Box::new(runner));

        let mut harness = harness(app);
        harness.run_steps(2);
        harness.get_by_label("Save as…").click();
        harness.run_steps(2);
        assert_eq!(harness.state().export_path, "/tmp/evidence-bundle.zip");
        assert!(
            crate::gates::export_evidence(true, true, true, &harness.state().export_path)
                .blockers
                .is_empty()
        );

        harness.get_by_label("Save as…").click();
        harness.run_steps(2);
        assert_eq!(harness.state().export_path, "/tmp/already.zip");

        harness.get_by_label("Browse…").click();
        harness.run_steps(2);
        assert_eq!(harness.state().trace_path, "/tmp/recorded-trace.zip");

        let recorded = calls.lock().unwrap();
        assert_eq!(recorded.len(), 3);
        assert_eq!(recorded[0].kind, MockDialogKind::SaveFile);
        assert_eq!(recorded[0].filters, super::ZIP_FILTERS);
        assert_eq!(recorded[1].kind, MockDialogKind::SaveFile);
        assert_eq!(recorded[2].kind, MockDialogKind::PickFile);
        assert_eq!(recorded[2].filters, super::ZIP_FILTERS);
    }

    #[test]
    fn dialog_cancel_leaves_existing_path_and_pending_dialog_blocks_duplicates() {
        let (mut app, _input, _output) = app();
        let ctx = egui::Context::default();
        app.capability_path = "/existing/cap.json".into();
        let (handle, pending_future) = PendingDialogHandle::new();
        let (runner, calls) =
            MockDialogRunner::new(vec![pending_future, MockDialogRunner::ready(None)]);
        app.set_dialog_runner(Box::new(runner));

        // Opening a pending dialog schedules repaints and ignores duplicate requests.
        app.open_dialog(super::DialogTarget::CapabilityPath, &ctx);
        assert!(app.active_dialog.is_some());
        assert_eq!(
            app.next_repaint_delay(Instant::now()),
            Some(Duration::from_millis(100))
        );
        app.open_dialog(super::DialogTarget::ContractPath, &ctx);
        assert_eq!(calls.lock().unwrap().len(), 1);

        // Resolving the pending future wakes repaint and applies the path on next poll.
        handle.resolve(Some(PathBuf::from("/picked/new-cap.json")));
        app.poll(&ctx);
        assert!(app.active_dialog.is_none());
        assert_eq!(app.capability_path, "/picked/new-cap.json");

        // Cancelling (None) leaves the existing value unchanged.
        app.open_dialog(super::DialogTarget::CapabilityPath, &ctx);
        assert!(app.active_dialog.is_none());
        assert_eq!(app.capability_path, "/picked/new-cap.json");
        assert_eq!(calls.lock().unwrap().len(), 2);
    }

    #[test]
    fn ctrl_o_shortcut_in_editor_opens_capability_picker() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Editor;
        let (runner, calls) = MockDialogRunner::new(vec![MockDialogRunner::ready(Some(
            "/tmp/shortcut-capability.json",
        ))]);
        app.set_dialog_runner(Box::new(runner));

        let mut harness = harness(app);
        harness.run_steps(2);
        harness.key_press_modifiers(egui::Modifiers::CTRL, egui::Key::O);
        harness.run_steps(2);

        assert_eq!(
            harness.state().capability_path,
            "/tmp/shortcut-capability.json"
        );
        let recorded = calls.lock().unwrap();
        assert_eq!(recorded.len(), 1);
        assert_eq!(recorded[0].kind, MockDialogKind::PickFile);
        assert_eq!(recorded[0].filters, super::CAPABILITY_JSON_FILTERS);
    }

    #[derive(Debug)]
    struct TestDroppedFile(PathBuf);

    impl egui::DroppedFile for TestDroppedFile {
        fn path(&self) -> &std::path::Path {
            &self.0
        }

        fn bytes(&self) -> Result<Vec<u8>, String> {
            Ok(Vec::new())
        }
    }

    #[test]
    fn dropped_files_populate_capability_and_trace_paths_and_ignore_other_extensions() {
        let (mut app, _input, _output) = app();
        app.capability_path = "/initial/cap.json".into();
        app.trace_path = "/initial/trace.zip".into();

        let mut harness = harness(app);
        harness.run_steps(1);

        // Dropping an unrelated file does not overwrite existing paths.
        harness
            .input_mut()
            .dropped_files
            .push(std::sync::Arc::new(TestDroppedFile(PathBuf::from(
                "/tmp/readme.txt",
            ))));
        harness.step();
        assert_eq!(harness.state().capability_path, "/initial/cap.json");
        assert_eq!(harness.state().trace_path, "/initial/trace.zip");

        // Dropping .json and .zip files populates capability_path and trace_path.
        harness
            .input_mut()
            .dropped_files
            .push(std::sync::Arc::new(TestDroppedFile(PathBuf::from(
                "/tmp/dropped-capability.json",
            ))));
        harness
            .input_mut()
            .dropped_files
            .push(std::sync::Arc::new(TestDroppedFile(PathBuf::from(
                "/tmp/dropped-trace.ZIP",
            ))));
        harness.step();
        assert_eq!(
            harness.state().capability_path,
            "/tmp/dropped-capability.json"
        );
        assert_eq!(harness.state().trace_path, "/tmp/dropped-trace.ZIP");
    }

    #[test]
    fn live_timeline_facet_dropdown_sends_canonical_wire_token() {
        let (mut app, input, _output) = app();
        app.ops.insert("jarvis.run.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-facets".into();
        app.run = Some(snapshot());
        app.records = vec![record_with_observation("act-1", Some("obs-1"))];
        app.total_records = 1;
        app.timeline_facets = Some(crate::model::TimelineFacets {
            kinds: vec![crate::model::TimelineFacetOption {
                value: "control_refused".into(),
                label: "Control refused".into(),
                count: 2,
            }],
            stages: vec![crate::model::TimelineFacetOption {
                value: "outcome_reconciliation".into(),
                label: "Reconciliation".into(),
                count: 1,
            }],
            actors: vec![crate::model::TimelineFacetOption {
                value: "model_recovery".into(),
                label: "Assisted recovery".into(),
                count: 3,
            }],
        });

        let mut harness = harness(app);
        harness.run_steps(2);

        // Each facet ComboBox carries an accessible name.
        for name in ["Kind", "Stage", "Actor"] {
            assert!(
                harness
                    .query_by_role_and_label(Role::ComboBox, name)
                    .is_some(),
                "missing {name} combo box label"
            );
        }

        // Open Actor facet ComboBox and select plain-language label "Assisted recovery (3)".
        harness.get_by_value("Actor: All").click();
        harness.run_steps(2);
        harness.get_by_label("Assisted recovery (3)").click();
        harness.run_steps(2);

        assert_eq!(harness.state().timeline_filter.actor, "model_recovery");
        let req: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req["op"], "jarvis.run.get");
        assert_eq!(req["params"]["actor"], "model_recovery");
    }

    #[test]
    fn live_timeline_stepper_supports_buttons_arrow_keys_and_ignores_focused_text() {
        let (mut app, _input, _output) = app();
        app.ops.insert("jarvis.frame.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-step".into();
        app.run = Some(snapshot());
        app.records = vec![
            record_with_observation("act-1", Some("obs-1")),
            record_with_observation("act-2", Some("obs-2")),
            record_with_observation("act-3", Some("obs-3")),
        ];
        app.total_records = 3;

        let mut harness = harness(app);
        harness.run_steps(2);

        // Button stepping: Next -> 0, Next -> 1, Previous -> 0.
        harness.get_by_label("Next step").click();
        harness.run_steps(2);
        assert_eq!(harness.state().selected_record, Some(0));

        harness.get_by_label("Next step").click();
        harness.run_steps(2);
        assert_eq!(harness.state().selected_record, Some(1));

        harness.get_by_label("Previous step").click();
        harness.run_steps(2);
        assert_eq!(harness.state().selected_record, Some(0));

        // ArrowDown advances selection when no text input has focus.
        harness.key_press(egui::Key::ArrowDown);
        harness.run_steps(2);
        assert_eq!(harness.state().selected_record, Some(1));

        // ArrowUp moves selection back.
        harness.key_press(egui::Key::ArrowUp);
        harness.run_steps(2);
        assert_eq!(harness.state().selected_record, Some(0));

        // Focus the Search text field: ArrowDown must NOT change selected_record.
        harness.get_by_label("Search").click();
        harness.run_steps(2);
        harness.key_press(egui::Key::ArrowDown);
        harness.run_steps(2);
        assert_eq!(
            harness.state().selected_record,
            Some(0),
            "ArrowDown must be ignored when a text input holds keyboard focus"
        );
    }

    #[test]
    fn non_observation_record_retains_cross_page_before_and_switches_to_after_frame() {
        let (mut app, input, output) = app();
        app.ops.insert("jarvis.frame.get".into());
        app.tab = Tab::Run;
        app.run_id = "run-links".into();
        app.run = Some(snapshot());
        let mut non_obs = record_with_observation("act-mid", None);
        non_obs.before_observation_id = Some("obs-prev-page".into());
        non_obs.after_observation_id = Some("obs-next-page".into());
        app.records = vec![non_obs];
        app.total_records = 10;

        let mut harness = harness(app);
        harness.run_steps(2);

        // Selecting non-observation row defaults to Before capture and requests obs-prev-page.
        harness
            .get_by_label("1 · Action · After · act-mid · Worker · epoch 3")
            .click();
        harness.run_steps(2);
        assert_eq!(
            harness.state().frame_slot,
            crate::timeline_stepper::FrameSlot::Before
        );
        let req1: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req1["op"], "jarvis.frame.get");
        assert_eq!(req1["params"]["observation_id"], "obs-prev-page");

        output
            .send(frame_reply(req1["id"].as_str().unwrap(), "obs-prev-page"))
            .unwrap();
        harness.run_steps(2);
        assert_eq!(
            harness
                .state()
                .displayed_observation
                .as_ref()
                .map(|o| o.observation_id.as_str()),
            Some("obs-prev-page")
        );

        // Clicking "After" in frame_ui switches slot and requests obs-next-page.
        harness.get_by_role_and_label(Role::Button, "After").click();
        harness.run_steps(2);
        assert_eq!(
            harness.state().frame_slot,
            crate::timeline_stepper::FrameSlot::After
        );
        let req2: Value = serde_json::from_slice(&input.try_recv().unwrap()).unwrap();
        assert_eq!(req2["op"], "jarvis.frame.get");
        assert_eq!(req2["params"]["observation_id"], "obs-next-page");

        output
            .send(frame_reply(req2["id"].as_str().unwrap(), "obs-next-page"))
            .unwrap();
        harness.run_steps(2);
        assert_eq!(
            harness
                .state()
                .displayed_observation
                .as_ref()
                .map(|o| o.observation_id.as_str()),
            Some("obs-next-page")
        );
    }

    #[test]
    fn offline_trace_replay_steps_through_shared_stepper_and_shows_state_diff() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Evidence;
        let replay_value = json!({
            "initial": {
                "run_id": "run-off",
                "session_id": "sess-off",
                "epoch": 1,
                "sequence": 0,
                "phase": "admitted",
                "step_index": 0
            },
            "state": {
                "run_id": "run-off",
                "session_id": "sess-off",
                "epoch": 2,
                "sequence": 2,
                "phase": "cancelled",
                "step_index": 0,
                "reason": "operator cancel"
            },
            "steps": [
                {
                    "index": 0,
                    "event": {
                        "sequence": 1,
                        "run_id": "run-off",
                        "session_id": "sess-off",
                        "epoch": 1,
                        "kind": "pause",
                        "reason": "operator pause"
                    },
                    "after": {
                        "run_id": "run-off",
                        "session_id": "sess-off",
                        "epoch": 2,
                        "sequence": 1,
                        "phase": "paused",
                        "step_index": 0,
                        "reason": "operator pause"
                    }
                },
                {
                    "index": 1,
                    "event": {
                        "sequence": 2,
                        "run_id": "run-off",
                        "session_id": "sess-off",
                        "epoch": 2,
                        "kind": "cancel",
                        "reason": "operator cancel"
                    },
                    "after": {
                        "run_id": "run-off",
                        "session_id": "sess-off",
                        "epoch": 2,
                        "sequence": 2,
                        "phase": "cancelled",
                        "step_index": 0,
                        "reason": "operator cancel"
                    }
                }
            ]
        });
        app.trace_replay
            .set_loaded(Payload::from_value(replay_value));

        let mut harness = harness(app);
        harness.run_steps(2);

        assert!(harness.query_by_label("Offline trace timeline").is_some());
        // Step onto step 1 via shared "Next step" button.
        harness.get_by_label("Next step").click();
        harness.run_steps(2);
        assert_eq!(harness.state().trace_selected_step, Some(0));
        assert!(
            harness
                .query_by_label("Per-step reconstructed state diff")
                .is_some()
        );
        assert!(harness.query_by_label("Step 1 · Pause").is_some());

        // Step onto step 2.
        harness.get_by_label("Next step").click();
        harness.run_steps(2);
        assert_eq!(harness.state().trace_selected_step, Some(1));
        assert!(harness.query_by_label("Step 2 · Cancel").is_some());

        // Filter offline trace by Kind = "Cancel (1)".
        harness.get_by_value("Kind: All").click();
        harness.run_steps(2);
        harness.get_by_label("Cancel (1)").click();
        harness.run_steps(2);
        assert_eq!(harness.state().trace_filter_kind, "cancel");
        assert!(harness.query_by_label("1 step(s)  (↑ / ↓)").is_some());
    }

    #[test]
    fn truncated_offline_replay_falls_back_to_events_and_says_so() {
        let (mut app, _input, _output) = app();
        app.tab = Tab::Evidence;
        app.trace_replay.set_loaded(Payload::from_value(json!({
            "state": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
            "steps_truncated": true
        })));
        app.trace_journal.set_loaded(Payload::from_value(json!({
            "initial": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
            "state": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
            "events": [{"sequence": 1, "epoch": 1, "kind": "pause"}]
        })));
        let mut harness = harness(app);
        harness.run_steps(2);
        assert!(
            harness
                .query_by_label_contains("too large for stepped replay")
                .is_some()
        );
        assert!(harness.query_by_label("Offline trace timeline").is_some());
    }

    #[test]
    fn replay_step_before_is_reconstructed_from_initial_and_previous_step() {
        let state = |seq: u64, phase: &str| json!({"run_id": "r", "session_id": "s", "epoch": 1, "sequence": seq, "phase": phase, "step_index": 0});
        let replay: crate::model::TraceReplay = serde_json::from_value(json!({
            "initial": state(0, "admitted"),
            "state": state(2, "cancelled"),
            "steps": [
                {"index": 0, "event": {"kind": "pause"}, "after": state(1, "paused")},
                {"index": 1, "event": {"kind": "cancel"}, "after": state(2, "cancelled")}
            ]
        }))
        .unwrap();
        assert_eq!(replay.step_before(0).unwrap().phase, "admitted");
        assert_eq!(replay.step_before(1).unwrap().phase, "paused");
        assert_eq!(replay.step_before(1).unwrap().sequence, 1);
        assert!(replay.step_before(3).is_none());
        assert!(!replay.steps_truncated);
    }

    #[test]
    fn frame_ui_reuses_frame_cache_across_repaints_and_clears_on_resets() {
        let (mut app, _input, _output) = app();
        let obs: Observation = serde_json::from_value(json!({
            "observation_id": "obs-cache-1",
            "epoch": 2,
            "complete": true,
            "window": {
                "pid": 1,
                "window_id": 1,
                "title": "Bank",
                "foreground": true,
                "bounds": {"x": 0.0, "y": 0.0, "width": 400.0, "height": 300.0},
                "scale": 1.0
            },
            "nodes": [
                {
                    "id": "n-root",
                    "role": "window",
                    "name": "Bank Window",
                    "enabled": true,
                    "editable": false,
                    "actions": [],
                    "native_path": [0],
                    "bounds": {"x": 0.0, "y": 0.0, "width": 400.0, "height": 300.0}
                },
                {
                    "id": "n-form",
                    "role": "group",
                    "name": "Lookup Form",
                    "enabled": true,
                    "editable": false,
                    "actions": [],
                    "native_path": [0, 0],
                    "bounds": {"x": 10.0, "y": 10.0, "width": 380.0, "height": 200.0}
                },
                {
                    "id": "n-btn",
                    "role": "button",
                    "name": "Export CSV",
                    "enabled": true,
                    "editable": false,
                    "actions": ["press"],
                    "identifier": "btn-export",
                    "native_path": [0, 0, 1],
                    "bounds": {"x": 40.0, "y": 40.0, "width": 120.0, "height": 32.0}
                }
            ],
            "screenshot": {"mime_type": "image/png", "base64": "", "width": 400, "height": 300}
        }))
        .unwrap();

        app.tab = Tab::Run;
        app.run_id = "run-cache".into();
        let mut run = snapshot();
        run.observation = Some(Arc::new(obs));
        app.run = Some(run);
        app.picked_node_id = Some("n-btn".into());

        let mut harness = harness(app);
        // Repaint several times with unchanged observation, empty query, and picked node.
        harness.run_steps(5);
        assert_eq!(harness.state().frame_cache.tree_build_count(), 1);
        assert_eq!(harness.state().frame_cache.filter_build_count(), 0);
        assert_eq!(harness.state().frame_cache.picked_ancestor_build_count(), 1);

        // Changing tree_search rebuilds only the filtered slice, not the base tree or picked ancestors.
        harness.state_mut().tree_search = "export".into();
        harness.run_steps(4);
        assert_eq!(harness.state().frame_cache.tree_build_count(), 1);
        assert_eq!(harness.state().frame_cache.filter_build_count(), 1);
        assert_eq!(harness.state().frame_cache.picked_ancestor_build_count(), 1);

        // show_latest_frame clears the frame cache.
        harness.state_mut().show_latest_frame();
        assert!(harness.state().frame_cache.is_empty());

        // Repainting repopulates the cache, and select_run_in_place clears it again.
        harness.run_steps(2);
        assert_eq!(harness.state().frame_cache.tree_build_count(), 2);
        harness.state_mut().select_run_in_place("run-other".into());
        assert!(harness.state().frame_cache.is_empty());
    }

    #[test]
    #[ignore = "headless timing benchmark; run with --ignored --nocapture"]
    fn bench_timeline_headless() {
        use std::time::Instant;

        fn median_us(mut samples: Vec<u128>) -> u128 {
            samples.sort_unstable();
            samples[samples.len() / 2]
        }

        fn make_observation(id: &str, node_count: usize, value_suffix: &str) -> Observation {
            let mut nodes = Vec::with_capacity(node_count);
            for i in 0..node_count {
                nodes.push(crate::model::Node {
                    id: format!("n-{i}"),
                    role: if i == 0 {
                        "window".into()
                    } else {
                        "text_field".into()
                    },
                    name: format!("Field {i}"),
                    value: Some(if i % 25 == 0 {
                        format!("val-{i}-{value_suffix}")
                    } else {
                        format!("val-{i}")
                    }),
                    enabled: true,
                    editable: i % 2 == 0,
                    actions: vec!["press".into()],
                    native_path: vec![0, i as u32],
                    identifier: Some(format!("id-{i}")),
                    parent: if i == 0 { None } else { Some("n-0".into()) },
                    bounds: Some(crate::model::Bounds {
                        x: 0.0,
                        y: (i as f64) * 10.0,
                        width: 100.0,
                        height: 20.0,
                    }),
                });
            }
            Observation {
                observation_id: id.into(),
                epoch: 1,
                complete: true,
                truncated_reason: String::new(),
                window: crate::model::Window {
                    pid: 42,
                    window_id: 7,
                    title: "Bench App".into(),
                    foreground: true,
                    bounds: None,
                    scale: Some(1.0),
                },
                nodes,
                screenshot: crate::model::Screenshot {
                    mime_type: "image/png".into(),
                    base64: String::new(),
                    width: 800,
                    height: 600,
                },
            }
        }

        const FRAMES: usize = 200;

        // 1. 4,096 live records repaints
        {
            let (mut app, _input, _output) = app();
            app.tab = Tab::Run;
            app.run_id = "run-bench-live".into();
            app.run = Some(snapshot());
            let mut records = Vec::with_capacity(4096);
            for i in 0..4096 {
                let mut r = record_with_observation(&format!("act-{i}"), None);
                r.epoch = (i / 100) as u64 + 1;
                r.stage = match i % 3 {
                    0 => "before".into(),
                    1 => "action".into(),
                    _ => "after".into(),
                };
                records.push(r);
            }
            app.records = records;
            app.total_records = 4096;
            app.matched_records = 4096;

            let mut harness = harness(app);
            // Warm up 2 frames
            harness.run_steps(2);
            let mut times = Vec::with_capacity(FRAMES);
            for _ in 0..FRAMES {
                let t0 = Instant::now();
                harness.step();
                times.push(t0.elapsed().as_micros());
            }
            eprintln!(
                "[BENCH] live_4096_records: median={} us (min={} us, max={} us), cache_bytes={}, sync_hits={}, full_rebuilds={}",
                median_us(times.clone()),
                times.iter().min().copied().unwrap_or(0),
                times.iter().max().copied().unwrap_or(0),
                harness.state().live_timeline.estimated_bytes(),
                harness.state().live_timeline.sync_hits,
                harness.state().live_timeline.full_rebuilds,
            );
        }

        // 2. 4,096 offline trace events repaints
        {
            let (mut app, _input, _output) = app();
            app.tab = Tab::Evidence;
            let mut events = Vec::with_capacity(4096);
            for i in 0..4096 {
                events.push(json!({
                    "sequence": i + 1,
                    "epoch": (i / 100) + 1,
                    "kind": match i % 4 {
                        0 => "observe",
                        1 => "action_dispatch",
                        2 => "verify",
                        _ => "pause",
                    },
                    "action_id": format!("act-{i}"),
                    "reason": if i % 20 == 0 { "timeout_retry" } else { "" },
                }));
            }
            app.trace_journal.set_loaded(Payload::from_value(json!({
                "initial": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
                "state": {"run_id": "r", "session_id": "s", "epoch": 41, "sequence": 4096, "phase": "completed", "step_index": 4096},
                "events": events,
            })));

            let mut harness = harness(app);
            harness.run_steps(2);
            let mut times = Vec::with_capacity(FRAMES);
            for _ in 0..FRAMES {
                let t0 = Instant::now();
                harness.step();
                times.push(t0.elapsed().as_micros());
            }
            eprintln!(
                "[BENCH] offline_4096_events: median={} us (min={} us, max={} us), cache_bytes={}, payload_hits={}, filter_hits={}",
                median_us(times.clone()),
                times.iter().min().copied().unwrap_or(0),
                times.iter().max().copied().unwrap_or(0),
                harness.state().offline_timeline.estimated_bytes(),
                harness.state().offline_timeline.payload_hits,
                harness.state().offline_timeline.filter_hits,
            );
        }

        // 3. Repeated stepping across 2,000-node observations
        {
            let (mut app, _input, _output) = app();
            app.tab = Tab::Run;
            app.run_id = "run-bench-diff".into();
            app.run = Some(snapshot());
            let mut r0 = record_with_observation("obs-0", None);
            r0.observation = Some(make_observation("obs-0", 2000, "v0"));
            let mut r1 = record_with_observation("obs-1", None);
            r1.observation = Some(make_observation("obs-1", 2000, "v1"));
            let mut r2 = record_with_observation("obs-2", None);
            r2.observation = Some(make_observation("obs-2", 2000, "v2"));
            app.records = vec![r0, r1, r2];
            app.total_records = 3;
            app.matched_records = 3;
            app.selected_record = Some(1);

            let mut harness = harness(app);
            // Prime both pairs (0->1 and 1->2)
            harness.state_mut().selected_record = Some(1);
            harness.step();
            harness.state_mut().selected_record = Some(2);
            harness.step();

            let mut times = Vec::with_capacity(FRAMES);
            for i in 0..FRAMES {
                harness.state_mut().selected_record = Some(if i % 2 == 0 { 1 } else { 2 });
                let t0 = Instant::now();
                harness.step();
                times.push(t0.elapsed().as_micros());
            }
            eprintln!(
                "[BENCH] diff_2000_nodes_stepping: median={} us (min={} us, max={} us), cache_bytes={}, hits={}, misses={}",
                median_us(times.clone()),
                times.iter().min().copied().unwrap_or(0),
                times.iter().max().copied().unwrap_or(0),
                harness.state().diff_cache.estimated_bytes(),
                harness.state().diff_cache.hits,
                harness.state().diff_cache.misses,
            );
        }
    }

    #[test]
    fn repeated_run_ui_and_trace_summary_repaints_hit_view_model_caches() {
        // Live run timeline: repeated repaints with unchanged records hit cache.
        let (mut app, _input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-cache-test".into();
        app.run = Some(snapshot());
        app.records = vec![
            record_with_observation("act-1", None),
            record_with_observation("act-2", None),
        ];
        app.total_records = 2;
        app.matched_records = 2;

        let mut harness = harness(app);
        harness.step();
        let rebuilds_after_first = harness.state().live_timeline.full_rebuilds;
        let facet_rebuilds_after_first = harness.state().live_timeline.facet_rebuilds;
        let rows_formatted_after_first = harness.state().live_timeline.rows_formatted;
        assert_eq!(rebuilds_after_first, 1);
        assert_eq!(facet_rebuilds_after_first, 1);
        assert_eq!(rows_formatted_after_first, 2);

        for _ in 0..5 {
            harness.step();
        }
        assert_eq!(
            harness.state().live_timeline.full_rebuilds,
            rebuilds_after_first
        );
        assert_eq!(
            harness.state().live_timeline.facet_rebuilds,
            facet_rebuilds_after_first
        );
        assert_eq!(
            harness.state().live_timeline.rows_formatted,
            rows_formatted_after_first
        );
        assert!(harness.state().live_timeline.sync_hits >= 5);

        // Direct mutation to app.records must automatically trigger a rebuild.
        harness.state_mut().records[0].action_id = "act-direct-mutation".into();
        harness.step();
        assert_eq!(
            harness.state().live_timeline.full_rebuilds,
            rebuilds_after_first + 1
        );
        assert!(harness.state().live_timeline.row_labels()[0].contains("act-direct-mutation"));

        // Offline trace timeline: repeated repaints with unchanged payload & filters hit cache.
        harness.state_mut().tab = Tab::Evidence;
        harness
            .state_mut()
            .trace_journal
            .set_loaded(Payload::from_value(json!({
                "initial": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
                "state": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 2, "phase": "completed", "step_index": 2},
                "events": [
                    {"sequence": 1, "epoch": 1, "kind": "observe", "action_id": "act-a", "reason": ""},
                    {"sequence": 2, "epoch": 1, "kind": "verify", "action_id": "act-b", "reason": ""}
                ]
            })));
        harness.step();
        assert_eq!(harness.state().offline_timeline.payload_rebuilds, 1);
        assert_eq!(harness.state().offline_timeline.facet_rebuilds, 1);
        assert_eq!(harness.state().offline_timeline.filter_rebuilds, 1);

        for _ in 0..5 {
            harness.step();
        }
        assert_eq!(harness.state().offline_timeline.payload_rebuilds, 1);
        assert_eq!(harness.state().offline_timeline.facet_rebuilds, 1);
        assert_eq!(harness.state().offline_timeline.filter_rebuilds, 1);
        assert!(harness.state().offline_timeline.payload_hits >= 5);
        assert!(harness.state().offline_timeline.filter_hits >= 5);

        // Direct mutation to app.trace_replay must trigger a cache rebuild with matching labels.
        harness
            .state_mut()
            .trace_replay
            .set_loaded(Payload::from_value(json!({
                "initial": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 0, "phase": "admitted", "step_index": 0},
                "state": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 1, "phase": "completed", "step_index": 1},
                "steps": [
                    {
                        "event": {"sequence": 1, "epoch": 1, "kind": "observe", "action_id": "act-replay", "reason": ""},
                        "after": {"run_id": "r", "session_id": "s", "epoch": 1, "sequence": 1, "phase": "completed", "step_index": 1}
                    }
                ]
            })));
        harness.step();
        assert_eq!(harness.state().offline_timeline.payload_rebuilds, 2);
        assert!(harness.state().offline_timeline.row_labels()[0].contains("act-replay"));
    }

    #[test]
    fn stepping_across_observations_reuses_accessibility_diff_cache() {
        let make_obs = |id: &str, value: &str| Observation {
            observation_id: id.into(),
            epoch: 1,
            complete: true,
            truncated_reason: String::new(),
            window: crate::model::Window {
                pid: 1,
                window_id: 2,
                title: "Bank".into(),
                foreground: true,
                bounds: None,
                scale: Some(1.0),
            },
            nodes: vec![crate::model::Node {
                id: "n-1".into(),
                role: "text_field".into(),
                name: "Status".into(),
                value: Some(value.into()),
                enabled: true,
                editable: false,
                actions: vec![],
                native_path: vec![0, 1],
                identifier: None,
                parent: None,
                bounds: None,
            }],
            screenshot: crate::model::Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 100,
                height: 100,
            },
        };

        let (mut app, _input, _output) = app();
        app.tab = Tab::Run;
        app.run_id = "run-diff-cache".into();
        app.run = Some(snapshot());
        let mut r0 = record_with_observation("obs-0", None);
        r0.observation = Some(make_obs("obs-0", "v0"));
        let mut r1 = record_with_observation("obs-1", None);
        r1.observation = Some(make_obs("obs-1", "v1"));
        let mut r2 = record_with_observation("obs-2", None);
        r2.observation = Some(make_obs("obs-2", "v2"));
        app.records = vec![r0, r1, r2];
        app.total_records = 3;
        app.matched_records = 3;
        app.selected_record = Some(1);

        let mut harness = harness(app);
        // Visit pair (obs-0 -> obs-1)
        harness.step();
        assert_eq!(harness.state().diff_cache.misses, 1);

        // Step to (obs-1 -> obs-2)
        harness.state_mut().selected_record = Some(2);
        harness.step();
        assert_eq!(harness.state().diff_cache.misses, 2);

        // Step back to (obs-0 -> obs-1) and back to (obs-1 -> obs-2): must hit cache!
        harness.state_mut().selected_record = Some(1);
        harness.step();
        harness.state_mut().selected_record = Some(2);
        harness.step();
        assert_eq!(harness.state().diff_cache.misses, 2);
        assert!(harness.state().diff_cache.hits >= 2);

        // Switching runs clears both live timeline and diff cache.
        harness.state_mut().select_run_in_place("run-other".into());
        assert_eq!(harness.state().diff_cache.len(), 0);
        assert!(harness.state().live_timeline.row_labels().is_empty());
    }
}
