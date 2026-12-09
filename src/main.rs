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
                .unwrap_or(false),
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
    fn tools(&self) -> Vec<Value> {
        vec![
            json!({"type":"function","name":"soundcloud_play","description":"Найти песню по названию и исполнителю и включить из SoundCloud на колонке.","parameters":{"type":"object","properties":{"query":{"type":"string","description":"Исполнитель и название песни"}},"required":["query"]}}),
            json!({"type":"function","name":"soundcloud_control","description":"Остановить SoundCloud или перемотать звучащий трек на указанное число секунд.","parameters":{"type":"object","properties":{"action":{"type":"string","enum":["stop","seek"]},"seconds":{"type":"integer","description":"Смещение в секундах, назад — отрицательное"}},"required":["action"]}}),
        ]
    }
    fn request(&self, method: &str, params: Value) -> Response<'_> {
        let enabled = self.0.borrow().soundcloud;
        let is_tool = method == "tool";
        let is_voice = method == "voice.command";
        Box::pin(async move {
            if is_voice {
                if !enabled { return Ok(json!({"status":"declined"})); }
                let Some(request) = voice::parse(params["text"].as_str().unwrap_or("")) else { return Ok(json!({"status":"declined"})); };
                let answer = tokio::task::spawn_blocking(move || cloud_request(request)).await.map_err(|_| "Остановлен обработчик SoundCloud".to_string())?;
                return Ok(voice::reply(answer));
            }
            if !is_tool {
                return Ok(Value::Null);
            }
            if !enabled {
                return Err("Включите «SoundCloud для Джарвиса» в настройках музыкального плагина.".into());
            }
            let args = &params["arguments"];
            let request = match params["name"].as_str() {
                Some("soundcloud_play") => json!({"Action":"play","Query":args["query"]}),
                Some("soundcloud_control")
                    if matches!(args["action"].as_str(), Some("stop" | "seek" | "phrase")) =>
                {
                    json!({"Action":args["action"],"Query":args["phrase"].as_str().unwrap_or(""),"Seconds":args["seconds"].as_i64().unwrap_or(0)})
                }
                _ => return Err("Неизвестная команда SoundCloud.".into()),
            };
            tokio::task::spawn_blocking(move || cloud_request(request))
                .await
                .map_err(|_| "Остановлен обработчик SoundCloud".to_string())?
        })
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
        .set_read_timeout(Some(Duration::from_secs(14)))
        .map_err(|e| e.to_string())?;
    writeln!(socket, "{request}").map_err(|_| "Не удалось передать запрос SoundCloud.")?;
    let mut reply = String::new();
    socket
        .take(4096)
        .read_to_string(&mut reply)
        .map_err(|_| "SoundCloud не ответил вовремя.")?;

    // The worker returns one JSON string.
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
