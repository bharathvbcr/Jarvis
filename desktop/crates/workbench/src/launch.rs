use std::path::{Path, PathBuf};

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
                        .map_err(|e| format!("Cannot resolve backend path '{}': {e}", pair[1]))?,
                )
            }
            "--root" if root.is_none() => {
                root = Some(
                    PathBuf::from(&pair[1])
                        .canonicalize()
                        .map_err(|e| format!("Cannot resolve workspace root '{}': {e}", pair[1]))?,
                )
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
                        .to_string()
                })?
                .canonicalize()
                .map_err(|e| format!("Cannot resolve inferred workspace root: {e}"))?
        }
    };
    let backend = match backend {
        Some(backend) => backend,
        None => {
            let expected = root
                .join("build")
                .join(format!("jarvis{}", std::env::consts::EXE_SUFFIX));
            expected.canonicalize().map_err(|e| {
                format!(
                    "Cannot resolve backend binary '{}': {e}",
                    expected.display()
                )
            })?
        }
    };
    if !backend.is_file() || !root.is_dir() {
        return Err("Backend must be a file and root must be a directory".into());
    }
    Ok((backend, root))
}

pub fn extract_raw_paths(args: &[String]) -> (String, String) {
    let mut backend = String::new();
    let mut root = String::new();
    for pair in args.chunks(2) {
        if pair.len() != 2 {
            break;
        }
        match pair[0].as_str() {
            "--backend" if backend.is_empty() => backend = pair[1].clone(),
            "--root" if root.is_empty() => root = pair[1].clone(),
            _ => {}
        }
    }
    (backend, root)
}

pub fn resolve_explicit_paths(backend: &str, root: &str) -> Result<(PathBuf, PathBuf), String> {
    let backend = backend.trim();
    let root = root.trim();
    let mut args = Vec::new();
    if !backend.is_empty() {
        args.push("--backend".to_string());
        args.push(backend.to_string());
    }
    if !root.is_empty() {
        args.push("--root".to_string());
        args.push(root.to_string());
    }
    if args.is_empty() {
        return Err("Enter a backend binary path and workspace root to launch.".into());
    }
    resolve_paths(&args, Path::new(""))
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
