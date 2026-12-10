use jarvis_workbench::app::Workbench;
#[cfg(test)]
use jarvis_workbench::launch::{package_root, resolve_paths};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    if args == ["--help"] {
        println!(
            "jarvis-workbench [--backend PATH] [--root PATH]\nPackaged build locations infer these paths; other locations require explicit paths."
        );
        return Ok(());
    }
    let executable = std::env::current_exe().ok();
    let options = eframe::NativeOptions {
        viewport: eframe::egui::ViewportBuilder::default()
            .with_title("Jarvis Workbench")
            .with_inner_size([1280.0, 900.0])
            .with_min_inner_size([960.0, 720.0]),
        ..Default::default()
    };
    let result = eframe::run_native(
        "Jarvis Workbench",
        options,
        Box::new(move |context| {
            context.egui_ctx.set_visuals(eframe::egui::Visuals::light());
            Ok(Box::new(Workbench::from_launch_args(
                &args,
                executable.as_deref(),
            )))
        }),
    );
    jarvis_workbench::transport::finish_shutdown()?;
    result?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::{package_root, resolve_paths};
    use std::path::{Path, PathBuf};

    #[test]
    fn packaged_layouts_resolve_without_current_directory() {
        let root = Path::new("/submission");
        let plain = root
            .join("build")
            .join(format!("jarvis-workbench{}", std::env::consts::EXE_SUFFIX));
        let app = root
            .join("build/JarvisWorkbench.app/Contents/MacOS")
            .join(format!("jarvis-workbench{}", std::env::consts::EXE_SUFFIX));
        assert_eq!(package_root(&plain), Some(root));
        assert_eq!(package_root(&app), Some(root));
        for ambiguous in [
            "/tmp/jarvis-workbench",
            "/Applications/JarvisWorkbench.app/Contents/MacOS/jarvis-workbench",
            "/submission/build/unrelated",
        ] {
            assert_eq!(package_root(Path::new(ambiguous)), None);
        }
    }

    #[test]
    fn explicit_paths_override_ambiguous_executable_location()
    -> Result<(), Box<dyn std::error::Error>> {
        let executable = std::env::current_exe()?.canonicalize()?;
        let root = executable
            .parent()
            .ok_or("test executable has no directory")?
            .to_path_buf();
        let args = vec![
            "--backend".into(),
            executable.to_string_lossy().into_owned(),
            "--root".into(),
            root.to_string_lossy().into_owned(),
        ];
        assert_eq!(
            resolve_paths(&args, Path::new("/ambiguous/app"))?,
            (executable, root)
        );
        assert!(resolve_paths(&[], &PathBuf::from("/ambiguous/app")).is_err());
        assert!(resolve_paths(&["--root".into()], &PathBuf::from("/ambiguous/app")).is_err());
        Ok(())
    }
}
