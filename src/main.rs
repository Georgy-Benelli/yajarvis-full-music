mod voice;
use jarvis_plugin_sdk::{Map, Plugin, Response, Value, json, process};
use std::{io, os::unix::fs::PermissionsExt, process::Stdio};
use tokio::{io::AsyncWriteExt, process::Command, sync::watch};

#[derive(Clone, Copy, PartialEq)]
struct Options {
    lights: bool,
    replace: bool,
    soundcloud: bool,
}

impl Options {
    fn read(settings: &Map<String, Value>) -> Self {
        Self {
            soundcloud: settings
                .get("soundcloud")
                .and_then(Value::as_bool)
                .unwrap_or(true),
            lights: settings
                .get("lights")
                .and_then(Value::as_bool)
                .unwrap_or(true),
            replace: settings
                .get("replace")
                .and_then(Value::as_bool)
                .unwrap_or(true),
        }
    }
}

struct FullMusic(watch::Sender<Options>);

impl Plugin for FullMusic {
    fn configure(&self, settings: Map<String, Value>) {
        self.0.send_replace(Options::read(&settings));
    }
    fn request(&self, method: &str, params: Value) -> Response<'_> {
        let enabled = self.0.borrow().soundcloud;
        let method = method.to_owned();
        Box::pin(async move {
            let request = match method.as_str() {
                "voice.command" => {
                    let Some(r) =
                        voice::parse(params["text"].as_str().unwrap_or("")).filter(|_| enabled)
                    else {
                        return Ok(json!({"status":"declined"}));
                    };
                    r
                }
                "music" if !enabled => return Ok(disabled(&params)),
                "music" => music_request(&params)?,
                "volume" if enabled => json!({"Action":"volume","Volume":params["v"]}),
                "volume" => return Ok(Value::Null),
                _ => return Err("unsupported method".into()),
            };
            let out = tokio::task::spawn_blocking(move || cloud_request(request))
                .await
                .map_err(|_| "Остановлен обработчик SoundCloud".to_string())?;
            if method == "voice.command" {
                return Ok(voice::reply(out));
            }
            out
        })
    }
}

fn disabled(params: &Value) -> Value {
    let state = json!({"active":false,"playing":false,"paused":false});
    match params["op"].as_str() {
        Some("state" | "stop") => json!({"state":state,"value":true}),
        Some("snapshot" | "account") => {
            json!({"state":state,"value":{"source":"full-music","source_name":"SoundCloud","ready":false,"playing":false}})
        }
        _ => json!({"state":state,"error":"SoundCloud отключён в настройках плагина."}),
    }
}

fn music_request(params: &Value) -> Result<Value, String> {
    let op = params["op"].as_str().unwrap_or("");
    let args = &params["args"];
    match op {
        "play" | "propose" => {
            let query = args["query"].as_str().unwrap_or("").trim();
            if query.is_empty() || query.len() > 512 {
                return Err("Уточни название или исполнителя.".into());
            }
            Ok(json!({"Action":"play","Query":query,"Provider":true}))
        }
        "state" | "snapshot" | "pause" | "resume" | "stop" | "account" => Ok(json!({"Action":op})),
        "seek" => Ok(json!({"Action":"seek","Seconds":args["delta"],"Absolute":args["abs"]==true})),
        _ => Err("Операция не поддерживается в SoundCloud.".into()),
    }
}

fn cloud_request(request: Value) -> Result<Value, String> {
    use std::{
        io::{Read, Write},
        os::unix::net::UnixStream,
        time::Duration,
    };
    let mut socket =
        UnixStream::connect("soundcloud.sock").map_err(|_| "Служба SoundCloud ещё не готова.")?;
    socket
        .set_read_timeout(Some(Duration::from_secs(if request["Provider"] == true {
            55
        } else {
            14
        })))
        .map_err(|e| e.to_string())?;
    writeln!(socket, "{request}").map_err(|_| "Не удалось передать запрос SoundCloud.")?;
    let mut reply = String::new();
    socket
        .take(32768)
        .read_to_string(&mut reply)
        .map_err(|_| "SoundCloud не ответил вовремя.")?;

    // One JSON response per socket connection.
    serde_json::from_str(&reply).map_err(|_| "Некорректный ответ SoundCloud.".into())
}

async fn main_service() -> io::Result<()> {
    process::serve(|init| {
        let worker = std::env::current_exe()
            .map_err(|e| e.to_string())?
            .with_file_name("music-worker");
        let meta = worker.symlink_metadata().map_err(|e| e.to_string())?;
        if !meta.is_file() {
            return Err("Отсутствует music-worker".into());
        }
        std::fs::set_permissions(&worker, std::fs::Permissions::from_mode(0o700))
            .map_err(|e| e.to_string())?;
        let mut child = Command::new(worker)
            .env("PATH", "/opt/sbin:/opt/bin:/usr/sbin:/usr/bin:/sbin:/bin")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::inherit())
            .spawn()
            .map_err(|e| e.to_string())?;
        let mut input = child.stdin.take().unwrap();
        let (tx, mut rx) = watch::channel(Options::read(&init.settings));
        tokio::spawn(async move {
            loop {
                let cfg = *rx.borrow_and_update();
                let msg = format!("{} {} {}\n", cfg.lights, cfg.replace, cfg.soundcloud);
                if let Err(err) = input.write_all(msg.as_bytes()).await {
                    eprintln!("full-music: потеряна связь с обработчиком: {err}");
                    drop(input);
                    let _ = child.kill().await;
                    std::process::exit(1);
                }
                tokio::select! {
                    _ = child.wait() => {
                        // Let the host see a failed plugin instead of a dead worker.
                        eprintln!("full-music: процесс воспроизведения завершился");
                        std::process::exit(1);
                    }
                    changed = rx.changed() => if changed.is_err() { break; }
                }
            }
            drop(input);
            let _ = child.wait().await;
        });
        Ok(Box::new(FullMusic(tx)))
    })
    .await
}

#[tokio::main(flavor = "current_thread")]
async fn main() -> io::Result<()> {
    main_service().await
}

#[cfg(test)]
mod music_tests {
    use super::*;
    #[test]
    fn titles_need_no_prefix_and_no_access_to_generic_commands() {
        let q = "Кино — Группа крови";
        let r = music_request(&json!({"op":"play","args":{"query":q}})).unwrap();
        assert_eq!(r["Query"], q);
        assert_eq!(r["Provider"], true);
        assert!(voice::parse("включи свет").is_none());
        assert!(voice::parse("включи последнее видео на Apple TV").is_none());
        let manifest: Value = serde_json::from_str(include_str!("../plugin.json")).unwrap();
        assert!(
            manifest["provides"]
                .as_array()
                .unwrap()
                .contains(&json!("music"))
        );
        assert!(
            !manifest["command_prefixes"]
                .as_array()
                .unwrap()
                .contains(&json!("включи"))
        );
    }
    #[test]
    fn music_failure_never_returns_success() {
        assert!(music_request(&json!({"op":"play","args":{"query":" "}})).is_err());
        assert!(music_request(&json!({"op":"unsupported"})).is_err());
        assert!(disabled(&json!({"op":"play"}))["error"].is_string());
        assert_eq!(
            voice::reply(Ok(json!({"error":"сбой","state":{"active":false}})))["status"],
            "failed"
        );
    }
}
