mod voice;
mod route;
use jarvis_plugin_sdk::{Map, Plugin, Response, Value, json, process};
use std::{io, os::unix::fs::PermissionsExt, path::Path, process::Stdio, time::Duration};
use tokio::{
    io::AsyncWriteExt,
    process::{Child, ChildStdin, Command},
    sync::{mpsc, oneshot, watch},
};

#[derive(Clone, PartialEq)]
struct Options {
    profile: String,
    lights: bool,
    replace: bool,
    soundcloud: bool,
}

impl Options {
    fn read(settings: &Map<String, Value>) -> Self {
        Self {
            profile: profile(settings.get("profile").and_then(Value::as_str).unwrap_or("")),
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

/// Из ссылки или имени профиля оставляет только имя: «some-one».
fn profile(text: &str) -> String {
    let text = text.trim().to_lowercase();
    let tail = text.split_once("soundcloud.com/").map_or(text.as_str(), |(_, tail)| tail);
    tail.split(['/', '?', '#']).next().unwrap_or("").to_string()
}

/// Просьба перед песней: сверить маршрут VPN и, если он сменился, перезапустить обработчик.
type RouteCheck = oneshot::Sender<Result<(), String>>;

struct FullMusic(watch::Sender<Options>, mpsc::Sender<RouteCheck>);

async fn fresh_route(checks: &mpsc::Sender<RouteCheck>) -> Result<(), String> {
    let (reply, ready) = oneshot::channel();
    checks
        .send(reply)
        .await
        .map_err(|_| "Остановлен обработчик SoundCloud".to_string())?;
    ready
        .await
        .map_err(|_| "Остановлен обработчик SoundCloud".to_string())?
}

impl Plugin for FullMusic {
    fn configure(&self, settings: Map<String, Value>) {
        self.0.send_replace(Options::read(&settings));
    }
    fn tools(&self) -> Vec<Value> {
        vec![
            json!({"type":"function","name":"soundcloud_play","description":"Найти песню по названию и исполнителю и включить из SoundCloud на колонке.","parameters":{"type":"object","properties":{"query":{"type":"string","description":"Исполнитель и название песни"}},"required":["query"]}}),
            json!({"type":"function","name":"soundcloud_likes","description":"Включить треки пользователя из SoundCloud (его лайки) один за другим: «мои треки», «моя музыка», «мой плейлист».","parameters":{"type":"object","properties":{"shuffle":{"type":"boolean","description":"true — вперемешку, false — по порядку, с последних добавленных"}}}}),
            json!({"type":"function","name":"soundcloud_control","description":"Управлять звучащим SoundCloud: stop — остановить, seek — перемотать на указанное число секунд, next — следующий трек, shuffle — перемешать оставшиеся треки.","parameters":{"type":"object","properties":{"action":{"type":"string","enum":["stop","seek","next","shuffle"]},"seconds":{"type":"integer","description":"Смещение в секундах, назад — отрицательное"}},"required":["action"]}}),
        ]
    }
    fn request(&self, method: &str, params: Value) -> Response<'_> {
        let Options { soundcloud: enabled, profile, .. } = self.0.borrow().clone();
        let is_tool = method == "tool";
        let is_voice = method == "voice.command";
        let checks = self.1.clone();
        Box::pin(async move {
            if is_voice {
                if !enabled { return Ok(json!({"status":"declined"})); }
                let Some(mut request) = voice::parse(params["text"].as_str().unwrap_or("")) else { return Ok(json!({"status":"declined"})); };
                request["Profile"] = json!(profile);
                if starts_music(&request) && let Err(e) = fresh_route(&checks).await { return Ok(voice::reply(Err(e))); }
                // «Следующий трек» и «останови музыку» без SoundCloud — не нам: пусть ответит помощник.
                let shared = request["Shared"] == true;
                let answer = tokio::task::spawn_blocking(move || cloud_request(request)).await.map_err(|_| "Остановлен обработчик SoundCloud".to_string())?;
                if shared && answer.as_ref().map_or(true, |a| a == IDLE) { return Ok(json!({"status":"declined"})); }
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
                Some("soundcloud_likes") => json!({"Action":"likes","Profile":profile,"Shuffle":args["shuffle"] == true}),
                Some("soundcloud_control")
                    if matches!(args["action"].as_str(), Some("stop" | "seek" | "phrase" | "next" | "shuffle")) =>
                {
                    json!({"Action":args["action"],"Query":args["phrase"].as_str().unwrap_or(""),"Seconds":args["seconds"].as_i64().unwrap_or(0)})
                }
                _ => return Err("Неизвестная команда SoundCloud.".into()),
            };
            if starts_music(&request) {
                fresh_route(&checks).await?;
            }
            tokio::task::spawn_blocking(move || cloud_request(request))
                .await
                .map_err(|_| "Остановлен обработчик SoundCloud".to_string())?
        })
    }
}

/// Так обработчик отвечает, когда SoundCloud молчит.
const IDLE: &str = "SoundCloud сейчас не играет.";

fn starts_music(request: &Value) -> bool {
    request["Action"] == "play" || request["Action"] == "likes"
}

fn cloud_request(request: Value) -> Result<Value, String> {
    use std::{
        io::{Read, Write},
        os::unix::net::UnixStream,
        time::Duration,
    };
    // После смены маршрута обработчик поднимается заново: даём ему до 3 секунд.
    let mut tries = 60;
    let mut socket = loop {
        match UnixStream::connect(SOCKET) {
            Ok(socket) => break socket,
            Err(_) if tries > 0 => tries -= 1,
            Err(_) => return Err("Служба SoundCloud ещё не готова.".into()),
        }
        std::thread::sleep(Duration::from_millis(50));
    };
    socket
        .set_read_timeout(Some(Duration::from_secs(14)))
        .map_err(|e| e.to_string())?;
    // Одним куском: обработчик отвечает сразу после «}» и закрывает соединение.
    socket
        .write_all(format!("{request}\n").as_bytes())
        .map_err(|_| "Не удалось передать запрос SoundCloud.")?;
    let mut reply = String::new();
    socket
        .take(4096)
        .read_to_string(&mut reply)
        .map_err(|_| "SoundCloud не ответил вовремя.")?;

    // The worker returns one JSON string.
    serde_json::from_str(&reply).map_err(|_| "Некорректный ответ SoundCloud.".into())
}

const SOCKET: &str = "soundcloud.sock";

/// Обработчик на Go сам понимает HTTPS_PROXY, поэтому маршрут передаётся через окружение.
fn spawn_worker(worker: &Path, proxy: Option<&str>) -> io::Result<(Child, ChildStdin)> {
    let mut command = Command::new(worker);
    command
        .env("PATH", "/opt/sbin:/opt/bin:/usr/sbin:/usr/bin:/sbin:/bin")
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::inherit());
    if let Some(proxy) = proxy {
        command.env("HTTPS_PROXY", proxy);
    }
    let mut child = command.spawn()?;
    let input = child.stdin.take().unwrap();
    Ok((child, input))
}

async fn send_options(input: &mut ChildStdin, cfg: &Options) -> io::Result<()> {
    let line = format!("{} {} {}\n", cfg.lights, cfg.replace, cfg.soundcloud);
    input.write_all(line.as_bytes()).await
}

async fn supervise(
    worker: &Path,
    host: process::HostLink,
    rx: &mut watch::Receiver<Options>,
    checks: &mut mpsc::Receiver<RouteCheck>,
) -> io::Result<()> {
    // VPN может ещё подниматься: тогда начинаем напрямую, а перед песней маршрут сверяется снова.
    let mut proxy = route::proxy(host.network().await).unwrap_or_default();
    let (mut child, mut input) = spawn_worker(worker, proxy.as_deref())?;
    let cfg = rx.borrow_and_update().clone();
    send_options(&mut input, &cfg).await?;
    loop {
        tokio::select! {
            _ = child.wait() => return Err(io::Error::other("процесс воспроизведения завершился")),
            changed = rx.changed() => {
                if changed.is_err() { break; }
                let cfg = rx.borrow_and_update().clone();
                send_options(&mut input, &cfg).await?;
            }
            Some(reply) = checks.recv() => {
                let wanted = match route::proxy(host.network().await) {
                    Ok(wanted) => wanted,
                    Err(e) => { let _ = reply.send(Err(e)); continue; }
                };
                if wanted != proxy {
                    drop(input);
                    if tokio::time::timeout(Duration::from_secs(3), child.wait()).await.is_err() {
                        child.kill().await?;
                    }
                    let _ = std::fs::remove_file(SOCKET);
                    proxy = wanted;
                    (child, input) = spawn_worker(worker, proxy.as_deref())?;
                    let cfg = rx.borrow_and_update().clone();
                    send_options(&mut input, &cfg).await?;
                    eprintln!("full-music: SoundCloud идёт {}", if proxy.is_some() { "через VPN" } else { "напрямую" });
                }
                let _ = reply.send(Ok(()));
            }
        }
    }
    drop(input);
    let _ = child.wait().await;
    Ok(())
}

async fn main_service() -> io::Result<()> {
    process::serve_rpc(|init, host| {
        let worker = std::env::current_exe()
            .map_err(|e| e.to_string())?
            .with_file_name("music-worker");
        let meta = worker.symlink_metadata().map_err(|e| e.to_string())?;
        if !meta.is_file() {
            return Err("Отсутствует music-worker".into());
        }
        std::fs::set_permissions(&worker, std::fs::Permissions::from_mode(0o700))
            .map_err(|e| e.to_string())?;
        let (tx, mut rx) = watch::channel(Options::read(&init.settings));
        let (check, mut checks) = mpsc::channel(4);
        tokio::spawn(async move {
            // Let the host see a failed plugin instead of a dead worker.
            if let Err(err) = supervise(&worker, host, &mut rx, &mut checks).await {
                eprintln!("full-music: {err}");
                std::process::exit(1);
            }
        });
        Ok(Box::new(FullMusic(tx, check)))
    })
    .await
}

#[cfg(test)]
mod tests {
    #[test]
    fn profile_from_link_or_name() {
        for text in ["some-one", " https://soundcloud.com/Some-One ", "soundcloud.com/some-one/likes?x=1", "https://m.soundcloud.com/some-one#a"] {
            assert_eq!(super::profile(text), "some-one", "{text}");
        }
        assert_eq!(super::profile(""), "");
    }
}

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let result = main_service().await;
    if let Err(err) = &result {
        eprintln!("full-music: {err}");
    }
    // Чтение stdin держит среду tokio, пока ядро не закроет канал: выходим сами.
    // Обработчик увидит закрытый stdin и остановит музыку.
    std::process::exit(result.is_err().into());
}
