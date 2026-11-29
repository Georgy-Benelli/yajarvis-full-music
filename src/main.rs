use jarvis_plugin_sdk::{Map, Plugin, Response, Value, process};
use std::{io, os::unix::fs::PermissionsExt, process::Stdio};
use tokio::{io::AsyncWriteExt, process::Command, sync::watch};

#[derive(Clone, Copy, PartialEq)]
struct Options { lights: bool, replace: bool }

impl Options {
    fn read(settings: &Map<String, Value>) -> Self {
        Self {
            lights: settings.get("lights").and_then(Value::as_bool).unwrap_or(true),
            replace: settings.get("replace").and_then(Value::as_bool).unwrap_or(true),
        }
    }
}

struct FullMusic(watch::Sender<Options>);

impl Plugin for FullMusic {
    fn configure(&self, settings: Map<String, Value>) {
        self.0.send_replace(Options::read(&settings));
    }
    fn request(&self, _: &str, _: Value) -> Response<'_> {
        Box::pin(async { Ok(Value::Null) })
    }
}

async fn main_service() -> io::Result<()> {
    process::serve(|init| {
        let worker = std::env::current_exe().map_err(|e| e.to_string())?.with_file_name("music-worker");
        let meta = worker.symlink_metadata().map_err(|e| e.to_string())?;
        if !meta.is_file() { return Err("Отсутствует music-worker".into()); }
        std::fs::set_permissions(&worker, std::fs::Permissions::from_mode(0o700)).map_err(|e| e.to_string())?;
        let mut child = Command::new(worker)
            .env("PATH", "/opt/sbin:/opt/bin:/usr/sbin:/usr/bin:/sbin:/bin")
            .stdin(Stdio::piped()).stdout(Stdio::null()).stderr(Stdio::inherit())
            .spawn().map_err(|e| e.to_string())?;
        let mut input = child.stdin.take().unwrap();
        let (tx, mut rx) = watch::channel(Options::read(&init.settings));
        tokio::spawn(async move {
            loop {
                let cfg = *rx.borrow_and_update();
                let msg = format!("{} {}\n", cfg.lights, cfg.replace);
                if let Err(err) = input.write_all(msg.as_bytes()).await {
                    eprintln!("FkCensorData: потеряна связь с обработчиком: {err}");
                    drop(input);
                    let _ = child.kill().await;
                    std::process::exit(1);
                }
                tokio::select! {
                    _ = child.wait() => {
                        // Let the host see a failed plugin instead of a dead worker.
                        eprintln!("FkCensorData: процесс воспроизведения завершился");
                        std::process::exit(1);
                    }
                    changed = rx.changed() => if changed.is_err() { break; }
                }
            }
            drop(input);
            let _ = child.wait().await;
        });
        Ok(Box::new(FullMusic(tx)))
    }).await
}

#[tokio::main(flavor = "current_thread")]
async fn main() -> io::Result<()> { main_service().await }
