use eframe::egui;
use std::future::Future;
use std::path::PathBuf;
use std::pin::Pin;
use std::sync::Arc;
use std::task::{Wake, Waker};

pub(crate) type DialogFuture = Pin<Box<dyn Future<Output = Option<PathBuf>>>>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct FileFilter {
    pub(crate) name: &'static str,
    pub(crate) extensions: &'static [&'static str],
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct DialogRequest {
    pub(crate) title: &'static str,
    pub(crate) directory: Option<PathBuf>,
    pub(crate) file_name: Option<String>,
    pub(crate) filters: &'static [FileFilter],
}

pub(crate) trait DialogRunner {
    fn pick_file(&self, request: DialogRequest) -> DialogFuture;
    fn pick_folder(&self, request: DialogRequest) -> DialogFuture;
    fn save_file(&self, request: DialogRequest) -> DialogFuture;
}

pub(crate) struct RfdDialogRunner;

impl RfdDialogRunner {
    fn build_dialog(request: DialogRequest) -> rfd::AsyncFileDialog {
        let mut dialog = rfd::AsyncFileDialog::new().set_title(request.title);
        if let Some(dir) = request.directory.filter(|path| path.is_dir()) {
            dialog = dialog.set_directory(dir);
        }
        if let Some(file_name) = request.file_name.filter(|name| !name.is_empty()) {
            dialog = dialog.set_file_name(file_name);
        }
        for filter in request.filters {
            dialog = dialog.add_filter(filter.name, filter.extensions);
        }
        dialog
    }
}

impl DialogRunner for RfdDialogRunner {
    fn pick_file(&self, request: DialogRequest) -> DialogFuture {
        let dialog = Self::build_dialog(request);
        Box::pin(async move {
            dialog
                .pick_file()
                .await
                .map(|handle| handle.path().to_path_buf())
        })
    }

    fn pick_folder(&self, request: DialogRequest) -> DialogFuture {
        let dialog = Self::build_dialog(request);
        Box::pin(async move {
            dialog
                .pick_folder()
                .await
                .map(|handle| handle.path().to_path_buf())
        })
    }

    fn save_file(&self, request: DialogRequest) -> DialogFuture {
        let dialog = Self::build_dialog(request);
        Box::pin(async move {
            dialog
                .save_file()
                .await
                .map(|handle| handle.path().to_path_buf())
        })
    }
}

struct RepaintWaker(egui::Context);

impl Wake for RepaintWaker {
    fn wake(self: Arc<Self>) {
        self.0.request_repaint();
    }

    fn wake_by_ref(self: &Arc<Self>) {
        self.0.request_repaint();
    }
}

pub(crate) fn repaint_waker(ctx: &egui::Context) -> Waker {
    Waker::from(Arc::new(RepaintWaker(ctx.clone())))
}
