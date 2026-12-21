use crate::model::Observation;
use base64::{Engine, engine::general_purpose::STANDARD};
use eframe::egui::ColorImage;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::VecDeque;
use std::io::{BufRead, BufReader, Cursor, Read, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{self, Receiver, SyncSender, TryRecvError, TrySendError};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

pub const MAX_PENDING: usize = 8;
pub const MAX_RESPONSE: usize = 20 * 1024 * 1024;
pub const MAX_REQUEST: usize = 4 * 1024 * 1024;
pub const MAX_STDERR_LINES: usize = 200;
pub const MAX_STDERR_BYTES: usize = 16 * 1024;
const MAX_STDERR_LINE_BYTES: usize = 4 * 1024;
static SUPERVISORS: Mutex<Vec<std::thread::JoinHandle<()>>> = Mutex::new(Vec::new());

/// Bounded in-memory ring buffer for redacted backend stderr lines.
/// Raw stderr bytes are redacted before storage and never persisted to disk.
#[derive(Default)]
pub struct StderrBuffer {
    inner: Mutex<StderrRing>,
}

#[derive(Default)]
struct StderrRing {
    lines: VecDeque<String>,
    total_bytes: usize,
    truncated: bool,
}

impl StderrBuffer {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn push_raw_line(&self, raw_line: &str) {
        let mut redacted = redact_stderr_line(raw_line.trim_end_matches(['\r', '\n']));
        if redacted.is_empty() {
            return;
        }
        if redacted.len() > MAX_STDERR_BYTES {
            let suffix = "… [truncated]";
            let max_prefix = MAX_STDERR_BYTES.saturating_sub(suffix.len());
            let mut cut = max_prefix;
            while cut > 0 && !redacted.is_char_boundary(cut) {
                cut -= 1;
            }
            redacted.truncate(cut);
            redacted.push_str(suffix);
        }
        if let Ok(mut ring) = self.inner.lock() {
            while ring.lines.len() >= MAX_STDERR_LINES
                || ring.total_bytes + redacted.len() > MAX_STDERR_BYTES
            {
                if let Some(oldest) = ring.lines.pop_front() {
                    ring.total_bytes = ring.total_bytes.saturating_sub(oldest.len());
                    ring.truncated = true;
                } else {
                    break;
                }
            }
            ring.total_bytes += redacted.len();
            ring.lines.push_back(redacted);
        }
    }

    pub fn snapshot(&self) -> (Vec<String>, bool) {
        match self.inner.lock() {
            Ok(ring) => (ring.lines.iter().cloned().collect(), ring.truncated),
            Err(_) => (Vec::new(), false),
        }
    }

    pub fn is_empty(&self) -> bool {
        self.inner.lock().map_or(true, |ring| ring.lines.is_empty())
    }
}

/// Redacts common secret, credential, and API key patterns from a single stderr line.
pub fn redact_stderr_line(line: &str) -> String {
    let pass1 = redact_key_value_patterns(line);
    redact_known_token_prefixes(&pass1)
}

fn is_sensitive_key(key: &str) -> bool {
    let lower = key.to_ascii_lowercase();
    [
        "api_key",
        "apikey",
        "token",
        "secret",
        "password",
        "passwd",
        "pwd",
        "authorization",
        "credential",
        "private_key",
        "access_key",
        "client_secret",
        "bearer",
    ]
    .iter()
    .any(|needle| lower.contains(needle))
}

fn redact_key_value_patterns(input: &str) -> String {
    let bytes = input.as_bytes();
    let len = bytes.len();
    let mut out = String::with_capacity(len);
    let mut i = 0;

    while i < len {
        // Check for "Bearer <token>" (case-insensitive)
        if i + 7 <= len
            && input[i..].len() >= 7
            && input[i..i + 7].eq_ignore_ascii_case("bearer ")
            && (i == 0 || !bytes[i - 1].is_ascii_alphanumeric())
        {
            out.push_str(&input[i..i + 7]);
            i += 7;
            while i < len && bytes[i] == b' ' {
                out.push(' ');
                i += 1;
            }
            let start = i;
            while i < len
                && !matches!(
                    bytes[i],
                    b' ' | b'\t' | b',' | b';' | b'"' | b'\'' | b')' | b']' | b'}'
                )
            {
                i += 1;
            }
            if i > start {
                out.push_str("[REDACTED]");
            }
            continue;
        }

        // Check for identifier/key followed by '=' or ':' (including JSON `"key": "val"`)
        if bytes[i].is_ascii_alphabetic() || bytes[i] == b'_' {
            let key_start = i;
            while i < len
                && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_' || bytes[i] == b'-')
            {
                i += 1;
            }
            let key = &input[key_start..i];
            let after_key = i;
            // Optional closing quote for JSON keys like "api_key": "..."
            let mut sep_idx = after_key;
            if sep_idx < len && (bytes[sep_idx] == b'"' || bytes[sep_idx] == b'\'') {
                sep_idx += 1;
            }
            while sep_idx < len && bytes[sep_idx] == b' ' {
                sep_idx += 1;
            }
            if is_sensitive_key(key)
                && sep_idx < len
                && (bytes[sep_idx] == b'=' || bytes[sep_idx] == b':')
            {
                let sep = bytes[sep_idx];
                sep_idx += 1;
                while sep_idx < len && bytes[sep_idx] == b' ' {
                    sep_idx += 1;
                }
                // Preserve key + separator + spaces
                out.push_str(&input[key_start..sep_idx]);
                if sep_idx < len && (bytes[sep_idx] == b'"' || bytes[sep_idx] == b'\'') {
                    let quote = bytes[sep_idx];
                    out.push(quote as char);
                    sep_idx += 1;
                    while sep_idx < len && bytes[sep_idx] != quote {
                        if bytes[sep_idx] == b'\\' && sep_idx + 1 < len {
                            sep_idx += 2;
                        } else {
                            sep_idx += 1;
                        }
                    }
                    out.push_str("[REDACTED]");
                    if sep_idx < len && bytes[sep_idx] == quote {
                        out.push(quote as char);
                        sep_idx += 1;
                    }
                } else {
                    // For `Authorization: Bearer ...`, let the Bearer prefix stay visible
                    if sep == b':'
                        && sep_idx + 7 <= len
                        && input[sep_idx..sep_idx + 7].eq_ignore_ascii_case("bearer ")
                    {
                        out.push_str(&input[sep_idx..sep_idx + 7]);
                        sep_idx += 7;
                        while sep_idx < len && bytes[sep_idx] == b' ' {
                            out.push(' ');
                            sep_idx += 1;
                        }
                    }
                    let val_start = sep_idx;
                    while sep_idx < len
                        && !matches!(
                            bytes[sep_idx],
                            b' ' | b'\t' | b',' | b';' | b'"' | b'\'' | b')' | b']' | b'}'
                        )
                    {
                        sep_idx += 1;
                    }
                    if sep_idx > val_start {
                        out.push_str("[REDACTED]");
                    }
                }
                i = sep_idx;
                continue;
            }
            out.push_str(key);
            continue;
        }

        let ch = input[i..].chars().next().unwrap_or(' ');
        out.push(ch);
        i += ch.len_utf8();
    }

    out
}

fn redact_known_token_prefixes(input: &str) -> String {
    const PREFIXES: &[(&str, usize)] = &[
        ("AIza", 10),
        ("sk-", 10),
        ("ghp_", 10),
        ("gho_", 10),
        ("ghu_", 10),
        ("ghs_", 10),
        ("ghr_", 10),
        ("github_pat_", 10),
        ("AKIA", 12),
        ("xoxb-", 10),
        ("xoxp-", 10),
        ("xoxa-", 10),
        ("xoxr-", 10),
    ];

    let bytes = input.as_bytes();
    let len = bytes.len();
    let mut out = String::with_capacity(len);
    let mut i = 0;

    while i < len {
        let boundary = i == 0 || !(bytes[i - 1].is_ascii_alphanumeric() || bytes[i - 1] == b'_');
        if boundary {
            let mut matched_end = None;
            for &(prefix, min_suffix) in PREFIXES {
                if input[i..].starts_with(prefix) {
                    let mut end = i + prefix.len();
                    while end < len
                        && (bytes[end].is_ascii_alphanumeric()
                            || bytes[end] == b'_'
                            || bytes[end] == b'-')
                    {
                        end += 1;
                    }
                    if end - (i + prefix.len()) >= min_suffix {
                        matched_end = Some(end);
                        break;
                    }
                }
            }
            if let Some(end) = matched_end {
                out.push_str("[REDACTED]");
                i = end;
                continue;
            }
        }
        let ch = input[i..].chars().next().unwrap_or(' ');
        out.push(ch);
        i += ch.len_utf8();
    }

    out
}

fn read_stderr_stream(stderr: impl Read, buffer: &StderrBuffer) {
    let mut reader = BufReader::new(stderr);
    let mut raw = Vec::new();
    loop {
        raw.clear();
        let read = match reader
            .by_ref()
            .take(MAX_STDERR_LINE_BYTES as u64)
            .read_until(b'\n', &mut raw)
        {
            Ok(n) => n,
            Err(_) => break,
        };
        if read == 0 {
            break;
        }
        let text = String::from_utf8_lossy(&raw);
        buffer.push_raw_line(&text);
        raw.fill(0);
    }
    raw.fill(0);
}

/// Called after the native event loop returns, so process reaping never blocks
/// a live UI frame and child processes are not orphaned when main exits.
pub fn finish_shutdown() -> Result<(), String> {
    let handles = std::mem::take(
        &mut *SUPERVISORS
            .lock()
            .map_err(|_| "Backend supervisor lock failed")?,
    );
    for handle in handles {
        handle
            .join()
            .map_err(|_| "Backend supervisor failed during shutdown")?;
    }
    Ok(())
}

#[derive(Serialize)]
pub struct Request {
    pub id: String,
    pub op: String,
    pub params: Value,
}

#[derive(Deserialize)]
pub struct ApiError {
    pub code: String,
    pub message: String,
}

#[derive(Deserialize)]
pub struct Response {
    pub id: String,
    pub ok: bool,
    pub result: Option<Value>,
    pub error: Option<ApiError>,
}

pub struct Frame {
    pub observation_id: String,
    pub image: ColorImage,
}

pub enum Message {
    Reply {
        response: Response,
        frame: Option<Frame>,
        image_error: Option<String>,
    },
    Disconnected {
        reason: String,
        exit_code: Option<i32>,
    },
}

/// Bounded queues and dedicated pipe threads keep all process I/O and image
/// decoding off the UI thread. No automatic retry of uncertain operations.
pub struct Backend {
    requests: SyncSender<Vec<u8>>,
    messages: Receiver<Message>,
    stop: Arc<AtomicBool>,
    stderr: Arc<StderrBuffer>,
    exit_code: Arc<Mutex<Option<i32>>>,
}

impl Backend {
    pub fn spawn(binary: &Path, root: &Path) -> Result<Self, String> {
        let mut child = Command::new(binary)
            .arg("serve")
            .arg("--root")
            .arg(root)
            .current_dir(root)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .map_err(|e| format!("Cannot start backend: {e}"))?;
        let Some(mut input) = child.stdin.take() else {
            return Err("Backend stdin is unavailable".into());
        };
        let Some(output) = child.stdout.take() else {
            return Err("Backend stdout is unavailable".into());
        };
        let Some(stderr_pipe) = child.stderr.take() else {
            return Err("Backend stderr is unavailable".into());
        };
        let (requests, incoming) = mpsc::sync_channel::<Vec<u8>>(MAX_PENDING);
        let (outgoing, messages) = mpsc::sync_channel(MAX_PENDING);
        let stop = Arc::new(AtomicBool::new(false));
        let stderr = Arc::new(StderrBuffer::new());
        let exit_code: Arc<Mutex<Option<i32>>> = Arc::new(Mutex::new(None));
        let writer_stop = stop.clone();
        std::thread::spawn(move || {
            while !writer_stop.load(Ordering::Acquire) {
                match incoming.recv_timeout(Duration::from_millis(50)) {
                    Ok(mut bytes) => {
                        let failed = input
                            .write_all(&bytes)
                            .and_then(|()| input.flush())
                            .is_err();
                        bytes.fill(0);
                        if failed {
                            writer_stop.store(true, Ordering::Release);
                            break;
                        }
                    }
                    Err(mpsc::RecvTimeoutError::Timeout) => {}
                    Err(mpsc::RecvTimeoutError::Disconnected) => break,
                }
            }
        });
        let stderr_reader_buf = stderr.clone();
        std::thread::spawn(move || {
            read_stderr_stream(stderr_pipe, &stderr_reader_buf);
        });
        let reader_stop = stop.clone();
        let reader_exit_code = exit_code.clone();
        std::thread::spawn(move || {
            read_responses(output, &outgoing, Some(&reader_exit_code));
            reader_stop.store(true, Ordering::Release);
        });
        let supervisor_stop = stop.clone();
        let supervisor_exit_code = exit_code.clone();
        let supervisor = std::thread::spawn(move || {
            loop {
                match child.try_wait() {
                    Ok(Some(status)) => {
                        if let Ok(mut slot) = supervisor_exit_code.lock() {
                            *slot = status.code();
                        }
                        break;
                    }
                    Ok(None) if !supervisor_stop.load(Ordering::Acquire) => {
                        std::thread::sleep(Duration::from_millis(50))
                    }
                    _ => {
                        // The writer closes stdin first; allow bounded graceful
                        // backend cancellation before forcing process teardown.
                        let deadline = Instant::now() + Duration::from_millis(750);
                        while Instant::now() < deadline {
                            if let Ok(Some(status)) = child.try_wait() {
                                if let Ok(mut slot) = supervisor_exit_code.lock() {
                                    *slot = status.code();
                                }
                                return;
                            }
                            std::thread::sleep(Duration::from_millis(25));
                        }
                        let _ = child.kill();
                        if let Ok(status) = child.wait()
                            && let Ok(mut slot) = supervisor_exit_code.lock()
                        {
                            *slot = status.code();
                        }
                        break;
                    }
                }
            }
            supervisor_stop.store(true, Ordering::Release);
        });
        let mut supervisors = SUPERVISORS
            .lock()
            .map_err(|_| "Backend supervisor lock failed")?;
        let mut active = Vec::new();
        for prior in supervisors.drain(..) {
            if prior.is_finished() {
                prior
                    .join()
                    .map_err(|_| "Previous backend supervisor failed")?;
            } else {
                active.push(prior);
            }
        }
        active.push(supervisor);
        *supervisors = active;
        Ok(Self {
            requests,
            messages,
            stop,
            stderr,
            exit_code,
        })
    }

    pub fn stderr(&self) -> Arc<StderrBuffer> {
        self.stderr.clone()
    }

    pub fn exit_code(&self) -> Option<i32> {
        self.exit_code.lock().ok().and_then(|slot| *slot)
    }

    pub fn exit_code_handle(&self) -> Arc<Mutex<Option<i32>>> {
        self.exit_code.clone()
    }

    pub fn send(&self, request: Request) -> Result<(), String> {
        if self.stop.load(Ordering::Acquire) {
            return Err("Backend is disconnected; restart explicitly before continuing.".into());
        }
        let mut bytes = serde_json::to_vec(&request).map_err(|_| "Cannot serialize request")?;
        if bytes.len() >= MAX_REQUEST {
            return Err("Request exceeds 4 MiB".into());
        }
        bytes.push(b'\n');
        self.requests.try_send(bytes).map_err(|e| match e {
            TrySendError::Full(mut bytes) => {
                bytes.fill(0);
                "Backend queue is full; no request was submitted.".into()
            }
            TrySendError::Disconnected(mut bytes) => {
                bytes.fill(0);
                "Backend writer disconnected.".into()
            }
        })
    }

    pub fn poll(&self) -> Result<Message, TryRecvError> {
        self.messages.try_recv()
    }
    pub fn stop(&self) {
        self.stop.store(true, Ordering::Release);
    }

    pub fn stderr_lines(&self) -> Vec<String> {
        self.stderr.snapshot().0
    }

    #[cfg(test)]
    pub fn is_stopped(&self) -> bool {
        self.stop.load(Ordering::Acquire)
    }

    #[cfg(test)]
    pub fn test_pair() -> (Self, Receiver<Vec<u8>>, SyncSender<Message>) {
        let (requests, incoming) = mpsc::sync_channel(MAX_PENDING);
        let (outgoing, messages) = mpsc::sync_channel(MAX_PENDING);
        (
            Self {
                requests,
                messages,
                stop: Arc::new(AtomicBool::new(false)),
                stderr: Arc::new(StderrBuffer::new()),
                exit_code: Arc::new(Mutex::new(None)),
            },
            incoming,
            outgoing,
        )
    }
}

impl Drop for Backend {
    fn drop(&mut self) {
        self.stop();
    }
}

fn bounded_line(reader: &mut impl BufRead) -> Result<Option<Vec<u8>>, String> {
    let mut bytes = Vec::new();
    let read = reader
        .take(MAX_RESPONSE as u64 + 1)
        .read_until(b'\n', &mut bytes)
        .map_err(|_| "Backend read failed")?;
    if read == 0 {
        return Ok(None);
    }
    if bytes.len() > MAX_RESPONSE || bytes.last() != Some(&b'\n') {
        return Err("Backend emitted an oversized or unterminated response.".into());
    }
    Ok(Some(bytes))
}

fn read_responses(
    output: impl Read,
    outgoing: &SyncSender<Message>,
    exit_code: Option<&Mutex<Option<i32>>>,
) {
    read_responses_with_decoder(output, outgoing, exit_code, decode_frame);
}

fn read_responses_with_decoder(
    output: impl Read,
    outgoing: &SyncSender<Message>,
    exit_code: Option<&Mutex<Option<i32>>>,
    mut decoder: impl FnMut(&Observation) -> Result<Frame, String>,
) {
    let mut reader = BufReader::new(output);
    let mut last_live_frame: Option<(String, String)> = None;
    let result = (|| -> Result<(), String> {
        // Read until the stream ends. The shared stop flag is also raised by
        // the supervisor as soon as it reaps the child and by the writer on a
        // failed write, both of which can happen before this thread has seen
        // EOF; honoring it here would drop buffered replies and the
        // Disconnected message. A stopped backend still reaches EOF because
        // the supervisor kills the child after its grace period.
        loop {
            let Some(bytes) = bounded_line(&mut reader)? else {
                return Err("Backend closed its response stream.".into());
            };
            let response: Response = serde_json::from_slice(&bytes)
                .map_err(|_| "Backend emitted invalid JSON; raw response withheld.")?;
            if response.id.is_empty()
                || (response.ok && (response.result.is_none() || response.error.is_some()))
                || (!response.ok && response.error.is_none())
            {
                return Err("Backend response envelope is inconsistent.".into());
            }
            let mut frame = None;
            let mut image_error = None;
            if response.ok
                && let Some(result) = response.result.as_ref()
                && let Some(value) = frame_observation(result)
                && !value.is_null()
            {
                let is_job_frame = result.get("job_id").is_some();
                let run_id = result
                    .get("run_id")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                let obs_id = value
                    .get("observation_id")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                let base64 = value
                    .get("screenshot")
                    .and_then(|s| s.get("base64"))
                    .and_then(Value::as_str);
                if matches!(base64, Some("")) {
                    if !is_job_frame
                        && last_live_frame
                            .as_ref()
                            .is_some_and(|(last_run, _)| last_run == &run_id)
                    {
                        last_live_frame = None;
                    }
                } else if !is_job_frame
                    && matches!(base64, Some(b) if !b.is_empty())
                    && !obs_id.is_empty()
                    && last_live_frame
                        .as_ref()
                        .is_some_and(|(last_run, last_obs)| {
                            last_run == &run_id && last_obs == obs_id
                        })
                {
                    // Live frame already decoded on the preceding poll; skip PNG decode.
                } else {
                    match serde_json::from_value::<Observation>(value.clone()) {
                        Ok(observation) if !observation.screenshot.base64.is_empty() => {
                            match decoder(&observation) {
                                Ok(decoded) => {
                                    if is_job_frame {
                                        last_live_frame = None;
                                    } else {
                                        last_live_frame =
                                            Some((run_id, decoded.observation_id.clone()));
                                    }
                                    frame = Some(decoded);
                                }
                                Err(error) => image_error = Some(error),
                            }
                        }
                        Ok(_) => {}
                        Err(_) => {
                            image_error =
                                Some("Observation image envelope could not be decoded.".into())
                        }
                    }
                }
            }
            if outgoing
                .try_send(Message::Reply {
                    response,
                    frame,
                    image_error,
                })
                .is_err()
            {
                return Err("Backend response queue overflowed; connection stopped.".into());
            }
        }
    })();
    if let Err(reason) = result {
        let code = exit_code.and_then(|slot| slot.lock().ok().and_then(|guard| *guard));
        let _ = outgoing.try_send(Message::Disconnected {
            reason,
            exit_code: code,
        });
    }
}

fn frame_observation(result: &Value) -> Option<&Value> {
    if result.get("job_id").is_some() {
        if result.get("status").and_then(Value::as_str) != Some("succeeded")
            || result.get("operation").and_then(Value::as_str) != Some("jarvis.frame.get")
            || result.get("error").is_some_and(|error| !error.is_null())
        {
            return None;
        }
        result.get("result")?.get("observation")
    } else {
        result.get("observation")
    }
}

fn decode_frame(observation: &Observation) -> Result<Frame, String> {
    let shot = &observation.screenshot;
    if !observation.complete
        || observation.observation_id.is_empty()
        || shot.mime_type != "image/png"
        || shot.base64.len() > 16 * 1024 * 1024
        || shot.width == 0
        || shot.height == 0
        || u64::from(shot.width) * u64::from(shot.height) > 8_000_000
    {
        return Err("Incomplete, oversized or unsupported sanitized frame.".into());
    }
    let bytes = STANDARD
        .decode(&shot.base64)
        .map_err(|_| "Frame base64 is invalid")?;
    let mut reader = image::ImageReader::with_format(Cursor::new(&bytes), image::ImageFormat::Png);
    let mut limits = image::Limits::default();
    limits.max_image_width = Some(shot.width);
    limits.max_image_height = Some(shot.height);
    limits.max_alloc = Some(64 * 1024 * 1024);
    reader.limits(limits);
    let decoded = reader
        .decode()
        .map_err(|_| "PNG decode failed or exceeded image bounds")?;
    if decoded.width() != shot.width || decoded.height() != shot.height {
        return Err("Frame dimensions disagree.".into());
    }
    let pixels = decoded.into_rgba8();
    Ok(Frame {
        observation_id: observation.observation_id.clone(),
        image: ColorImage::from_rgba_unmultiplied(
            [shot.width as usize, shot.height as usize],
            pixels.as_raw(),
        ),
    })
}

#[cfg(test)]
mod tests {
    use super::{Backend, MAX_PENDING, Request, bounded_line};
    use std::io::Cursor;

    #[test]
    fn line_framing_refuses_truncation_and_keeps_adjacent_responses_separate() {
        let mut input = Cursor::new(b"{}\n{}\n");
        assert_eq!(bounded_line(&mut input).unwrap().unwrap(), b"{}\n");
        assert_eq!(bounded_line(&mut input).unwrap().unwrap(), b"{}\n");
        assert!(bounded_line(&mut input).unwrap().is_none());
        assert!(bounded_line(&mut Cursor::new(b"{}")).is_err());
    }

    #[test]
    fn image_worker_only_unwraps_successful_frame_jobs() {
        let result = serde_json::json!({"job_id":"job-1","operation":"jarvis.frame.get","status":"succeeded","result":{"observation":{"observation_id":"obs-1"}}});
        assert_eq!(
            super::frame_observation(&result).unwrap()["observation_id"],
            "obs-1"
        );
        for status in ["pending", "running", "failed", "cancelled"] {
            let mut changed = result.clone();
            changed["status"] = status.into();
            assert!(super::frame_observation(&changed).is_none());
        }
        let mut changed = result.clone();
        changed["operation"] = "jarvis.doctor".into();
        assert!(super::frame_observation(&changed).is_none());
        changed = result;
        changed["error"] = "inconsistent success".into();
        assert!(super::frame_observation(&changed).is_none());
    }

    #[test]
    fn full_queue_refuses_without_blocking_or_retrying() {
        let (backend, input, _) = Backend::test_pair();
        for i in 0..MAX_PENDING {
            backend
                .send(Request {
                    id: i.to_string(),
                    op: "operation".into(),
                    params: serde_json::json!({}),
                })
                .unwrap();
        }
        assert!(
            backend
                .send(Request {
                    id: "overflow".into(),
                    op: "operation".into(),
                    params: serde_json::json!({})
                })
                .is_err()
        );
        assert_eq!(input.try_iter().count(), MAX_PENDING);
    }

    #[test]
    fn screenshot_decoder_checks_completeness_dimensions_and_png() {
        use base64::{Engine, engine::general_purpose::STANDARD};
        let mut encoded = Cursor::new(Vec::new());
        image::DynamicImage::new_rgba8(2, 1)
            .write_to(&mut encoded, image::ImageFormat::Png)
            .unwrap();
        let mut observation: crate::model::Observation = serde_json::from_value(serde_json::json!({
            "observation_id":"capture-1","epoch":1,"complete":true,
            "window":{"pid":1,"window_id":1,"title":"test","foreground":true},"nodes":[],
            "screenshot":{"mime_type":"image/png","base64":STANDARD.encode(encoded.into_inner()),"width":2,"height":1}
        })).unwrap();
        assert_eq!(
            super::decode_frame(&observation)
                .unwrap()
                .image
                .resolution(),
            [2, 1]
        );
        observation.complete = false;
        assert!(super::decode_frame(&observation).is_err());
        observation.complete = true;
        observation.screenshot.width = 3;
        assert!(super::decode_frame(&observation).is_err());
        observation.screenshot.width = u32::MAX;
        assert!(super::decode_frame(&observation).is_err());
        observation.screenshot.width = 2;
        observation.screenshot.base64 = "not PNG".into();
        assert!(super::decode_frame(&observation).is_err());
    }

    #[test]
    fn read_responses_skips_redundant_live_decodes_and_resets_after_historical_or_omitted() {
        use base64::{Engine, engine::general_purpose::STANDARD};

        let mut encoded = Cursor::new(Vec::new());
        image::DynamicImage::new_rgba8(2, 1)
            .write_to(&mut encoded, image::ImageFormat::Png)
            .unwrap();
        let png_b64 = STANDARD.encode(encoded.into_inner());

        let obs = |id: &str, b64: &str| {
            serde_json::json!({
                "observation_id": id,
                "epoch": 1,
                "complete": true,
                "window": {"pid": 1, "window_id": 1, "title": "test", "foreground": true},
                "nodes": [],
                "screenshot": {"mime_type": "image/png", "base64": b64, "width": 2, "height": 1}
            })
        };

        let lines = [
            // 1. Initial live poll for obs-1 -> decodes once.
            serde_json::json!({"id": "1", "ok": true, "result": {"run_id": "run-1", "observation": obs("obs-1", &png_b64)}}),
            // 2. Duplicate live poll with same obs-1 and full PNG -> skips decode.
            serde_json::json!({"id": "2", "ok": true, "result": {"run_id": "run-1", "observation": obs("obs-1", &png_b64)}}),
            // 3. Steady-state live poll with omitted PNG (empty base64) -> skips decode and clears cache.
            serde_json::json!({"id": "3", "ok": true, "result": {"run_id": "run-1", "observation": obs("obs-1", "")}}),
            // 4. Re-requested live poll (e.g. after returning to live view) -> decodes again.
            serde_json::json!({"id": "4", "ok": true, "result": {"run_id": "run-1", "observation": obs("obs-1", &png_b64)}}),
            // 5. Historical frame via jarvis.frame.get -> decodes and clears live cache.
            serde_json::json!({"id": "5", "ok": true, "result": {"job_id": "job-1", "operation": "jarvis.frame.get", "status": "succeeded", "result": {"observation": obs("obs-0", &png_b64)}}}),
            // 6. Returning to live view with obs-1 -> decodes again.
            serde_json::json!({"id": "6", "ok": true, "result": {"run_id": "run-1", "observation": obs("obs-1", &png_b64)}}),
        ];
        let mut stream = String::new();
        for line in &lines {
            stream.push_str(&line.to_string());
            stream.push('\n');
        }

        let (out, input) = std::sync::mpsc::sync_channel(16);
        let mut decode_calls = 0usize;
        super::read_responses_with_decoder(
            Cursor::new(stream.as_bytes()),
            &out,
            None,
            |observation| {
                decode_calls += 1;
                super::decode_frame(observation)
            },
        );

        let mut frames = Vec::new();
        for _ in 0..lines.len() {
            match input.try_recv().unwrap() {
                super::Message::Reply {
                    frame, image_error, ..
                } => {
                    assert!(
                        image_error.is_none(),
                        "unexpected image_error: {image_error:?}"
                    );
                    frames.push(frame.map(|f| f.observation_id));
                }
                super::Message::Disconnected { reason, .. } => {
                    panic!("unexpected disconnect: {reason}")
                }
            }
        }
        assert_eq!(
            frames,
            vec![
                Some("obs-1".to_owned()),
                None,
                None,
                Some("obs-1".to_owned()),
                Some("obs-0".to_owned()),
                Some("obs-1".to_owned()),
            ]
        );
        assert_eq!(decode_calls, 4);
    }

    #[test]
    fn malformed_stream_withholds_raw_content_and_inconsistent_envelopes() {
        for raw in [b"secret text\n".as_slice(), b"{\"id\":\"x\",\"ok\":true}\n"] {
            let (out, input) = std::sync::mpsc::sync_channel(8);
            super::read_responses(Cursor::new(raw), &out, None);
            match input.try_recv().unwrap() {
                super::Message::Disconnected { reason, .. } => {
                    assert!(!reason.contains("secret text"))
                }
                _ => panic!("invalid stream accepted"),
            }
        }
    }

    #[cfg(unix)]
    #[test]
    fn stop_flag_raised_before_eof_does_not_lose_reply_or_disconnect() {
        use std::os::unix::fs::PermissionsExt;
        use std::time::{Duration, Instant};

        // The supervisor raises the shared stop flag as soon as it reaps the
        // child, which can be before the reader has seen EOF. Raise it first
        // here: the backend only writes after the flag is set.
        let dir = std::env::temp_dir().join(format!(
            "jarvis-workbench-stop-before-eof-test-{}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        let script = dir.join("late-reply.sh");
        std::fs::write(
            &script,
            "#!/bin/sh\nsleep 0.3\necho '{\"id\":\"r1\",\"ok\":true,\"result\":{}}'\nexit 3\n",
        )
        .unwrap();
        let mut perms = std::fs::metadata(&script).unwrap().permissions();
        perms.set_mode(0o755);
        std::fs::set_permissions(&script, perms).unwrap();

        let backend = Backend::spawn(&script, &dir).unwrap();
        backend.stop();
        let deadline = Instant::now() + Duration::from_secs(5);
        let (mut saw_reply, mut saw_disconnect) = (false, false);
        while Instant::now() < deadline && !saw_disconnect {
            match backend.poll() {
                Ok(super::Message::Reply { response, .. }) => {
                    assert_eq!(response.id, "r1");
                    saw_reply = true;
                }
                Ok(super::Message::Disconnected { .. }) => saw_disconnect = true,
                Err(_) => std::thread::sleep(Duration::from_millis(10)),
            }
        }
        drop(backend);
        let _ = std::fs::remove_dir_all(&dir);
        assert!(saw_reply, "reply written before EOF was dropped");
        assert!(saw_disconnect, "no Disconnected message after stop + EOF");
    }

    #[test]
    fn stderr_ring_buffer_enforces_line_and_byte_limits() {
        use super::{MAX_STDERR_BYTES, MAX_STDERR_LINES, StderrBuffer, read_stderr_stream};

        let buf = StderrBuffer::new();
        let mut data = String::new();
        for i in 0..250 {
            data.push_str(&format!("line-{i:03}\n"));
        }
        read_stderr_stream(Cursor::new(data.as_bytes()), &buf);
        let (lines, truncated) = buf.snapshot();
        assert!(truncated);
        assert_eq!(lines.len(), MAX_STDERR_LINES);
        assert_eq!(lines.first().unwrap(), "line-050");
        assert_eq!(lines.last().unwrap(), "line-249");

        // Verify 16 KiB byte cap with long lines.
        let byte_buf = StderrBuffer::new();
        let mut big = String::new();
        for i in 0..100 {
            big.push_str(&format!("entry-{i:03}-{}\n", "x".repeat(500)));
        }
        read_stderr_stream(Cursor::new(big.as_bytes()), &byte_buf);
        let (captured, _) = byte_buf.snapshot();
        let total_bytes: usize = captured.iter().map(String::len).sum();
        assert!(total_bytes <= MAX_STDERR_BYTES);
        assert!(captured.last().unwrap().starts_with("entry-099-"));
    }

    #[test]
    fn stderr_redaction_masks_keys_tokens_and_preserves_normal_diagnostics() {
        let cases = [
            (
                "WARN: GEMINI_API_KEY=AIzaSyTestSecret1234567890 failed",
                "AIzaSyTestSecret1234567890",
                "GEMINI_API_KEY=[REDACTED]",
            ),
            (
                "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.secretpayload",
                "eyJhbGciOiJIUzI1NiJ9",
                "Authorization: Bearer [REDACTED]",
            ),
            (
                "{\"api_key\": \"my-secret-value\", \"status\": \"ok\"}",
                "my-secret-value",
                "\"api_key\": \"[REDACTED]\"",
            ),
            (
                "crash with standalone sk-proj-1234567890abcdef in trace",
                "sk-proj-1234567890abcdef",
                "[REDACTED]",
            ),
            (
                "token=abc123456 password=hunter2",
                "hunter2",
                "token=[REDACTED] password=[REDACTED]",
            ),
        ];
        for (input, secret, expected_fragment) in cases {
            let redacted = super::redact_stderr_line(input);
            assert!(
                !redacted.contains(secret),
                "secret leaked in redacted output: {redacted}"
            );
            assert!(
                redacted.contains(expected_fragment),
                "expected fragment `{expected_fragment}` in `{redacted}`"
            );
        }
        let benign = "jarvis serve v0.2.0 starting (pid=41892, workspace=/tmp/jarvis)";
        assert_eq!(super::redact_stderr_line(benign), benign);
    }

    #[test]
    fn stderr_ring_buffer_bounds_memory_to_16_kib_and_evicts_oldest_lines() {
        let buf = super::StderrBuffer::new();
        for idx in 0..400 {
            buf.push_raw_line(&format!(
                "line-{idx:04} payload={} token=secret-{idx}",
                "x".repeat(80)
            ));
        }
        let (lines, truncated) = buf.snapshot();
        assert!(truncated, "overflow must mark buffer as truncated");
        let total_bytes: usize = lines.iter().map(String::len).sum();
        assert!(
            total_bytes <= super::MAX_STDERR_BYTES,
            "ring buffer exceeded 16 KiB: {total_bytes}"
        );
        assert!(
            lines.last().unwrap().contains("line-0399"),
            "newest line must be retained"
        );
        assert!(
            !lines.first().unwrap().contains("line-0000"),
            "oldest line must be evicted"
        );
        for line in &lines {
            assert!(!line.contains("secret-"), "secrets must never be stored");
        }
    }

    #[cfg(unix)]
    #[test]
    fn backend_captures_bounded_stderr_without_blocking_child_process() {
        use std::os::unix::fs::PermissionsExt;
        use std::time::{Duration, Instant};

        let dir = std::env::temp_dir().join(format!("jarvis-stderr-test-{}", std::process::id()));
        let _ = std::fs::create_dir_all(&dir);
        let script = dir.join("emit-stderr.sh");
        // Emit 300 lines (~120 KiB, well above Linux's 64 KiB pipe buffer) to stderr and exit.
        let payload = "e".repeat(400);
        let body = format!(
            "#!/bin/sh\ni=0\nwhile [ $i -lt 300 ]; do\n  echo \"err-$i-{payload}\" 1>&2\n  i=$((i+1))\ndone\n"
        );
        std::fs::write(&script, body).unwrap();
        let mut perms = std::fs::metadata(&script).unwrap().permissions();
        perms.set_mode(0o755);
        std::fs::set_permissions(&script, perms).unwrap();

        let backend = Backend::spawn(&script, &dir).unwrap();
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            assert!(
                Instant::now() < deadline,
                "child process blocked on stderr pipe"
            );
            match backend.poll() {
                Ok(super::Message::Disconnected { .. }) => break,
                _ => std::thread::sleep(Duration::from_millis(10)),
            }
        }
        // Allow stderr reader thread a brief moment to finish draining EOF.
        let drain_deadline = Instant::now() + Duration::from_secs(2);
        let lines = loop {
            let lines = backend.stderr_lines();
            if lines.last().is_some_and(|l| l.starts_with("err-299-"))
                || Instant::now() >= drain_deadline
            {
                break lines;
            }
            std::thread::sleep(Duration::from_millis(10));
        };
        assert!(!lines.is_empty());
        assert!(lines.len() <= super::MAX_STDERR_LINES);
        let total_bytes: usize = lines.iter().map(String::len).sum();
        assert!(total_bytes <= super::MAX_STDERR_BYTES);
        assert!(lines.last().unwrap().starts_with("err-299-"));

        drop(backend);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[test]
    fn spawned_backend_crash_captures_redacted_stderr_and_exit_code() {
        use std::os::unix::fs::PermissionsExt;
        use std::time::{Duration, Instant};

        let dir = std::env::temp_dir().join(format!(
            "jarvis-workbench-stderr-test-{}",
            std::process::id()
        ));
        let _ = std::fs::create_dir_all(&dir);
        let script = dir.join("fake-jarvis.sh");
        std::fs::write(
            &script,
            "#!/bin/sh\necho 'FATAL: startup failed GEMINI_API_KEY=AIzaSyCrashSecret1234567890' >&2\nexit 7\n",
        )
        .unwrap();
        let mut perms = std::fs::metadata(&script).unwrap().permissions();
        perms.set_mode(0o755);
        std::fs::set_permissions(&script, perms).unwrap();

        let backend = Backend::spawn(&script, &dir).unwrap();
        let stderr = backend.stderr();
        let exit_handle = backend.exit_code_handle();
        let deadline = Instant::now() + Duration::from_secs(5);
        let mut saw_disconnect = false;
        while Instant::now() < deadline {
            if let Ok(super::Message::Disconnected { .. }) = backend.poll() {
                saw_disconnect = true;
            }
            let (lines, _) = stderr.snapshot();
            let code = exit_handle.lock().ok().and_then(|g| *g);
            if saw_disconnect && !lines.is_empty() && code.is_some() {
                assert_eq!(code, Some(7));
                assert!(lines.iter().any(|l| l.contains("FATAL: startup failed")));
                assert!(lines.iter().all(|l| !l.contains("AIzaSyCrashSecret")));
                assert!(
                    lines
                        .iter()
                        .any(|l| l.contains("GEMINI_API_KEY=[REDACTED]"))
                );
                drop(backend);
                let _ = std::fs::remove_dir_all(&dir);
                return;
            }
            std::thread::sleep(Duration::from_millis(20));
        }
        let _ = std::fs::remove_dir_all(&dir);
        panic!("timed out waiting for crash stderr and exit code");
    }

    fn run_real_backend_handshake_catalog_and_compiler_error(
        binary: &std::path::Path,
        root: &std::path::Path,
    ) {
        use std::time::{Duration, Instant};
        let backend = Backend::spawn(binary, root).unwrap();
        let call = |id: &str, op: &str, params| {
            backend
                .send(Request {
                    id: id.into(),
                    op: op.into(),
                    params,
                })
                .unwrap();
            let deadline = Instant::now() + Duration::from_secs(5);
            loop {
                assert!(Instant::now() < deadline, "backend reply timed out");
                match backend.poll() {
                    Ok(super::Message::Reply { response, .. }) => {
                        assert_eq!(response.id, id);
                        break response;
                    }
                    Ok(super::Message::Disconnected { reason, .. }) => panic!("{reason}"),
                    Err(std::sync::mpsc::TryRecvError::Empty) => {
                        std::thread::sleep(Duration::from_millis(10))
                    }
                    Err(error) => panic!("{error}"),
                }
            }
        };
        for (id, op, params, expected_ok) in [
            (
                "hello",
                "hello",
                serde_json::json!({"protocol":1,"host":"workbench-test"}),
                true,
            ),
            (
                "catalog",
                "jarvis.catalog.list",
                serde_json::json!({}),
                true,
            ),
            (
                "compile",
                "jarvis.capability.compile",
                serde_json::json!({"source":"{}","register":false}),
                false,
            ),
        ] {
            assert_eq!(call(id, op, params).ok, expected_ok);
        }
        let registry = call("registry", "jarvis.run.list", serde_json::json!({}));
        assert!(registry.ok);
        let registry: crate::model::RunList =
            serde_json::from_value(registry.result.unwrap()).unwrap();
        assert_eq!(registry.total_runs, 0);
        assert!(registry.runs.is_empty());
        assert!(!registry.truncated);
        let mut source = include_str!("../../../../examples/balance.json").to_owned();
        // The native package owns the canonical fixture. An explicit path lets
        // this opt-in test prove Rust UI -> Go compiler compatibility without
        // copying an independently maintained fixture into Jarvis.
        if let Ok(path) = std::env::var("JARVIS_TEST_VISUAL_ANCHOR") {
            let bytes = std::fs::read(path).unwrap();
            assert!(bytes.len() <= 128 * 1024);
            let anchor: crate::editor::VisualAnchor = serde_json::from_slice(&bytes).unwrap();
            let mut document: serde_json::Value = serde_json::from_str(&source).unwrap();
            document["targets"]["visual_icon"] = serde_json::json!({"visual":anchor});
            document["steps"].as_array_mut().unwrap().insert(0, serde_json::json!({"id":"visual_click","kind":"click","target":"visual_icon","effect":"change"}));
            source = serde_json::to_string_pretty(&document).unwrap();
        }
        let accepted = call(
            "source-compile",
            "jarvis.capability.compile",
            serde_json::json!({"source":source,"register":false}),
        );
        assert!(
            accepted.ok,
            "canonical source compile: {}",
            accepted
                .error
                .as_ref()
                .map_or("missing error", |error| error.message.as_str())
        );
        let document = crate::editor::Document::from_compiled_source(&source).unwrap();
        let edited = document.source().unwrap();
        let round_trip = call(
            "form-compile",
            "jarvis.capability.compile",
            serde_json::json!({"source":edited,"register":false}),
        );
        assert!(
            round_trip.ok,
            "structured form compile: {}",
            round_trip
                .error
                .as_ref()
                .map_or("missing error", |error| error.message.as_str())
        );
        assert_eq!(
            accepted.result.unwrap()["capability"],
            round_trip.result.unwrap()["capability"],
            "structured forms must preserve every compiled field, including exact PNG and digest"
        );
        // An unknown run exercises the real asynchronous protocol without
        // opening a broker, verifier or native application.
        for (operation, params) in [
            (
                "jarvis.evidence.verify",
                serde_json::json!({"run_id":"missing-workbench-test-run"}),
            ),
            (
                "jarvis.anchor.create",
                serde_json::json!({"run_id":"missing-workbench-test-run","observation_id":"missing","epoch":1,"crop":{"x":0,"y":0,"width":8,"height":8},"search":{"x":0,"y":0,"width":64,"height":64},"click":{"x":4,"y":4}}),
            ),
        ] {
            let admitted = call("job-start", operation, params);
            assert!(admitted.ok);
            let admitted = admitted.result.unwrap();
            assert_eq!(admitted["status"], "pending");
            let id = admitted["job_id"].as_str().unwrap();
            let deadline = Instant::now() + Duration::from_secs(5);
            loop {
                assert!(
                    Instant::now() < deadline,
                    "failed job did not reach a terminal state"
                );
                let response = call("job-poll", "jarvis.job.get", serde_json::json!({"id":id}));
                assert!(response.ok);
                let result = response.result.unwrap();
                assert_eq!(result["job_id"], id);
                assert_eq!(result["operation"], operation);
                match result["status"].as_str().unwrap() {
                    "pending" | "running" => std::thread::sleep(Duration::from_millis(250)),
                    "failed" => {
                        assert!(!result["error"].as_str().unwrap().is_empty());
                        assert!(result.get("result").is_none());
                        break;
                    }
                    status => panic!("unexpected job status: {status}"),
                }
            }
        }
        drop(backend);
        super::finish_shutdown().unwrap();
    }

    #[test]
    #[ignore = "requires explicit JARVIS_TEST_BACKEND and JARVIS_TEST_ROOT; read-only real backend integration"]
    fn real_backend_handshake_catalog_and_compiler_error() {
        let binary = std::env::var("JARVIS_TEST_BACKEND").expect("JARVIS_TEST_BACKEND required");
        let root = std::env::var("JARVIS_TEST_ROOT").expect("JARVIS_TEST_ROOT required");
        run_real_backend_handshake_catalog_and_compiler_error(
            std::path::Path::new(&binary),
            std::path::Path::new(&root),
        );
    }

    /// Explicit live-compatibility entrypoint for cross-repo CI (`DevCouncil` consumer matrix).
    /// Enabled when `JARVIS_LIVE_COMPAT=1` is set; fails closed if `JARVIS_TEST_BACKEND` or
    /// `JARVIS_TEST_ROOT` is missing or if the live `jarvis serve` workbench handshake fails.
    #[test]
    fn live_backend_handshake_entrypoint() {
        let enabled = matches!(
            std::env::var("JARVIS_LIVE_COMPAT").as_deref(),
            Ok("1") | Ok("true") | Ok("TRUE") | Ok("yes")
        );
        if !enabled {
            return;
        }
        let binary = std::env::var("JARVIS_TEST_BACKEND")
            .expect("JARVIS_TEST_BACKEND required when JARVIS_LIVE_COMPAT=1");
        let root = std::env::var("JARVIS_TEST_ROOT")
            .expect("JARVIS_TEST_ROOT required when JARVIS_LIVE_COMPAT=1");
        run_real_backend_handshake_catalog_and_compiler_error(
            std::path::Path::new(&binary),
            std::path::Path::new(&root),
        );
    }
}
