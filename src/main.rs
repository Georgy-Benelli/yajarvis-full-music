mod route;
use std::sync::{
    Arc,
    atomic::{AtomicU64, Ordering},
};
mod voice;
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
    profiles: String,
    radio: bool,
    artist_queue: bool,
    lights: bool,
    replace: bool,
    soundcloud: bool,
}

impl Options {
    fn read(settings: &Map<String, Value>) -> Self {
        Self {
            profiles: settings
                .get("profiles")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .into(),
            radio: settings.get("radio") == Some(&Value::Bool(true)),
            artist_queue: settings
                .get("artist_queue")
                .and_then(Value::as_bool)
                .unwrap_or(false),
            profile: profile(
                settings
                    .get("profile")
                    .and_then(Value::as_str)
                    .unwrap_or(""),
            ),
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

impl Options {
    fn identity(&self, params: &Value) -> (String, String) {
        let speaker = [
            &params["args"]["speaker"],
            &params["speaker"],
            &params["ctx"]["speaker"],
        ]
        .into_iter()
        .find(|s| s["confident"] == true);
        let mut keys = Vec::new();
        if let Some(who) = speaker {
            for field in ["id", "name", "profile_id"] {
                if let Some(v) = who[field].as_str() {
                    keys.push(v)
                }
            }
        }
        if let Some(id) = params["profile"].as_str() {
            keys.push(id)
        }
        for key in keys {
            if key.trim().is_empty() {
                continue;
            }
            for row in self.profiles.split([',', ';', '\n']) {
                if let Some((name, nick)) = row.split_once('=') {
                    let slug = profile(nick);
                    if !slug.is_empty() && key.to_lowercase() == name.trim().to_lowercase() {
                        return (slug, format!("user:{}", name.trim().to_lowercase()));
                    }
                }
            }
        }
        (self.profile.clone(), format!("main:{}", self.profile))
    }
}
/// Из ссылки или имени профиля оставляет только имя: «some-one».
fn profile(text: &str) -> String {
    let text = text.trim().to_lowercase();
    let mut tail = text.as_str();
    if text.contains('/') {
        tail = tail
            .strip_prefix("https://")
            .or_else(|| tail.strip_prefix("http://"))
            .unwrap_or(tail);
        let Some((host, rest)) = tail.split_once('/') else {
            return String::new();
        };
        if !matches!(
            host,
            "soundcloud.com" | "m.soundcloud.com" | "www.soundcloud.com"
        ) {
            return String::new();
        }
        tail = rest;
    }
    let id = tail.split(['/', '?', '#']).next().unwrap_or("");
    if !(2..=64).contains(&id.len())
        || !id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
    {
        return String::new();
    }
    id.into()
}

/// Просьба перед песней: сверить маршрут VPN и, если он сменился, перезапустить обработчик.
type RouteCheck = oneshot::Sender<Result<(), String>>;

struct FullMusic(
    watch::Sender<Options>,
    mpsc::Sender<RouteCheck>,
    Arc<AtomicU64>,
    process::HostLink,
);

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
        let options = Options::read(&settings);
        if !options.soundcloud {
            self.2.fetch_add(1, Ordering::SeqCst);
        }
        self.0.send_replace(options);
    }
    fn tools(&self) -> Vec<Value> {
        vec![
            json!({"type":"function","name":"soundcloud_play","description":"Для SoundCloud. Для подборки передай только имя исполнителя и count одним вызовом. Для команды «следующая» используй soundcloud_control с next. Для обычной музыки используй play_music.","parameters":{"type":"object","properties":{"query":{"type":"string","description":"Исполнитель, название, «плейлист <название или публичная ссылка>», «моя волна» или «продолжи очередь»"},"count":{"type":"integer","minimum":1,"maximum":10,"description":"Сколько разных треков подряд, по умолчанию один"}},"required":["query"]}}),
            json!({"type":"function","name":"soundcloud_likes","description":"Включить треки пользователя из SoundCloud (его лайки) один за другим: «мои треки», «моя музыка», «мой плейлист».","parameters":{"type":"object","properties":{"shuffle":{"type":"boolean","description":"true — вперемешку, false — по порядку, с последних добавленных"}}}}),
            json!({"type":"function","name":"soundcloud_control","description":"Управлять звучащим SoundCloud: stop — остановить, seek — перемотать на указанное число секунд, next — «следующая» в текущей очереди без нового поиска, shuffle — перемешать оставшиеся треки.","parameters":{"type":"object","properties":{"action":{"type":"string","enum":["stop","seek","next","prev","pause","resume","shuffle"]},"seconds":{"type":"integer","description":"Смещение в секундах, назад — отрицательное"}},"required":["action"]}}),
        ]
    }
    fn request(&self, method: &str, params: Value) -> Response<'_> {
        let cfg = self.0.borrow().clone();
        let (profile, tag) = cfg.identity(&params);
        let Options {
            soundcloud: enabled,
            radio,
            artist_queue,
            ..
        } = cfg;
        let method = method.to_owned();
        let is_tool = method == "tool";
        let is_voice = method == "voice.command";
        let checks = self.1.clone();
        let sequence = self.2.clone();
        let host = self.3.clone();
        let began = std::time::Instant::now();
        Box::pin(async move {
            let decorate = |req: &mut Value| {
                req["Profile"] = json!(profile);
                req["Tag"] = json!(tag);
                if radio && starts_music(req) {
                    req["Radio"] = json!(true);
                }
            };
            if is_voice {
                if !enabled {
                    return Ok(json!({"status":"declined"}));
                }
                let Some(mut request) = voice::parse(params["text"].as_str().unwrap_or("")) else {
                    return Ok(json!({"status":"declined"}));
                };
                if artist_queue && request["Action"] == "play" {
                    request["ArtistQueue"] = json!(true);
                }
                if request["Action"] == "likes" {
                    if profile.is_empty() {
                        return Ok(json!({"status":"declined"}));
                    }
                    request["Profile"] = json!(profile);
                }
                let shared = request["Shared"] == true;
                decorate(&mut request);
                let answer = direct(&host, request, &checks, sequence, began).await;
                if shared && answer.as_ref().map_or(true, |a| a["error"] == IDLE) {
                    return Ok(json!({"status":"declined"}));
                }
                return Ok(voice::reply(answer));
            }
            if !is_tool {
                let mut request = match method.as_str() {
                    "music" if !enabled => return Ok(disabled(&params)),
                    "music" => music_request(&params)?,
                    "volume" if !enabled => return Ok(Value::Null),
                    "volume" => json!({"Action":"volume","Volume":params["v"]}),
                    _ => return Err("unsupported method".into()),
                };
                if artist_queue && request["Action"] == "play" {
                    request["ArtistQueue"] = json!(true);
                }
                if request["Action"] == "likes" {
                    request["Profile"] = json!(profile);
                }
                decorate(&mut request);
                return dispatch(request, &checks, sequence, began).await;
            }
            if !enabled {
                return Err(
                    "Включите «SoundCloud для Джарвиса» в настройках музыкального плагина.".into(),
                );
            }
            let args = &params["arguments"];
            let mut request = match params["name"].as_str() {
                Some("soundcloud_play") => {
                    voice::play(args["query"].as_str().unwrap_or(""), args["count"].as_u64())
                }
                Some("soundcloud_likes") => {
                    json!({"Action":"likes","Profile":profile,"Shuffle":args["shuffle"] == true})
                }
                Some("soundcloud_control")
                    if matches!(
                        args["action"].as_str(),
                        Some(
                            "stop"
                                | "seek"
                                | "phrase"
                                | "next"
                                | "shuffle"
                                | "pause"
                                | "resume"
                                | "prev"
                        )
                    ) =>
                {
                    json!({"Action":args["action"],"Query":args["phrase"].as_str().unwrap_or(""),"Seconds":args["seconds"].as_i64().unwrap_or(0)})
                }
                _ => return Err("Неизвестная команда SoundCloud.".into()),
            };
            if artist_queue && request["Action"] == "play" {
                request["ArtistQueue"] = json!(true);
            }
            decorate(&mut request);
            let out = direct(&host, request, &checks, sequence, began).await?;
            if let Some(e) = out["error"].as_str() {
                return Err(e.into());
            }
            out["message"]
                .as_str()
                .map(|s| json!(s))
                .ok_or_else(|| "Нет подтверждения от SoundCloud".into())
        })
    }
}

/// Так обработчик отвечает, когда SoundCloud молчит.
const IDLE: &str = "SoundCloud сейчас не играет.";

fn starts_music(request: &Value) -> bool {
    request["Action"] == "play" || request["Action"] == "likes"
}

// The host consumes the text of tool/voice replies only. A successful direct
// start must also select this provider for the core volume and transport loops.
// Ordinary music RPC replies already do that, including polling between tracks.
async fn direct(
    host: &process::HostLink,
    request: Value,
    checks: &mpsc::Sender<RouteCheck>,
    sequence: Arc<AtomicU64>,
    began: std::time::Instant,
) -> Result<Value, String> {
    let action = request["Action"].as_str().unwrap_or("").to_owned();
    let starting = starts_music(&request);
    let mut request = request;
    let expected = if starting || action == "stop" {
        let serial = sequence.fetch_add(1, Ordering::SeqCst) + 1;
        request["Serial"] = json!(serial);
        serial
    } else {
        sequence.load(Ordering::SeqCst)
    };
    let out = dispatch(request, checks, sequence.clone(), began).await?;
    if out
        .get("error")
        .and_then(Value::as_str)
        .is_some_and(|s| !s.is_empty())
    {
        return Ok(out);
    }
    if !(starting || matches!(action.as_str(), "stop" | "pause" | "resume")) {
        return Ok(out);
    }
    if expected != sequence.load(Ordering::SeqCst) {
        return Err("Запрос отменён.".into());
    }
    let state = &out["state"];
    if starting
        && (state["playing"] != true || state["cur"]["ID"].as_str().is_none_or(str::is_empty))
    {
        return Err("Нет подтверждения от плеера.".into());
    }
    if host
        .call("music.state", state.clone(), Duration::from_secs(2))
        .await
        .is_err()
    {
        eprintln!("full-music: music.state failed");
        if starting && sequence.load(Ordering::SeqCst) == expected {
            let _ = dispatch(json!({"Action":"stop"}), checks, sequence, began).await;
        }
        return Err(
            "YaJarvis не принял состояние SoundCloud. Проверьте доступ «Звук колонки».".into(),
        );
    }
    eprintln!("full-music: music.state {} confirmed", action);
    Ok(out)
}

async fn dispatch(
    mut request: Value,
    checks: &mpsc::Sender<RouteCheck>,
    sequence: Arc<AtomicU64>,
    began: std::time::Instant,
) -> Result<Value, String> {
    let start = starts_music(&request);
    if (start || request["Action"] == "stop") && request["Serial"].is_null() {
        request["Serial"] = json!(sequence.fetch_add(1, Ordering::SeqCst) + 1);
    }
    if start
        || matches!(
            request["Action"].as_str(),
            Some("enqueue" | "search" | "playlist_items")
        )
    {
        tokio::time::timeout(Duration::from_secs(8), fresh_route(checks))
            .await
            .map_err(|_| "Нет ответа от службы сети".to_string())??;
    }
    tokio::task::spawn_blocking(move || cloud_request(request, sequence, began))
        .await
        .map_err(|_| "Остановлен обработчик SoundCloud".to_owned())?
}

fn cloud_request(
    mut request: Value,
    sequence: Arc<AtomicU64>,
    began: std::time::Instant,
) -> Result<Value, String> {
    use std::{
        io::{Read, Write},
        os::unix::net::UnixStream,
        time::Duration,
    };
    // После смены маршрута обработчик поднимается заново: даём ему до 3 секунд.
    if starts_music(&request) && request["Serial"].as_u64() != Some(sequence.load(Ordering::SeqCst))
    {
        return Err("Запрос отменён.".into());
    }
    let mut tries = 60;
    let mut socket = loop {
        match UnixStream::connect(SOCKET) {
            Ok(socket) => break socket,
            Err(_) if tries > 0 => tries -= 1,
            Err(_) => return Err("Служба SoundCloud ещё не готова.".into()),
        }
        std::thread::sleep(Duration::from_millis(50));
    };
    if starts_music(&request) {
        if request["Serial"].as_u64() != Some(sequence.load(Ordering::SeqCst)) {
            return Err("Запрос отменён.".into());
        }
        let limit: u64 = if request["Provider"] == true {
            50000
        } else {
            12000
        };
        let left = limit.saturating_sub(began.elapsed().as_millis() as u64);
        if left < 100 {
            return Err("Истекло время запуска SoundCloud.".into());
        }
        request["TimeoutMs"] = json!(left);
    }
    socket
        .set_read_timeout(Some(Duration::from_secs(if request["Provider"] == true {
            55
        } else {
            14
        })))
        .map_err(|e| e.to_string())?;
    // Одним куском: обработчик отвечает сразу после «}» и закрывает соединение.
    socket
        .write_all(format!("{request}\n").as_bytes())
        .map_err(|_| "Не удалось передать запрос SoundCloud.")?;
    let mut reply = String::new();
    socket
        .take(1_048_576)
        .read_to_string(&mut reply)
        .map_err(|_| "SoundCloud не ответил вовремя.")?;

    // The worker returns one JSON object.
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
    for key in [
        "HTTPS_PROXY",
        "https_proxy",
        "HTTP_PROXY",
        "http_proxy",
        "NO_PROXY",
        "no_proxy",
    ] {
        command.env_remove(key);
    }
    if let Some(proxy) = proxy {
        command.env("HTTPS_PROXY", proxy);
    }
    let mut child = command.spawn()?;
    let input = child.stdin.take().unwrap();
    Ok((child, input))
}

async fn send_options(input: &mut ChildStdin, cfg: &Options, routed: bool) -> io::Result<()> {
    let line = format!(
        "{} {} {}\n",
        cfg.lights && routed,
        cfg.replace && routed,
        cfg.soundcloud && routed
    );
    input.write_all(line.as_bytes()).await
}

async fn supervise(
    worker: &Path,
    host: process::HostLink,
    rx: &mut watch::Receiver<Options>,
    checks: &mut mpsc::Receiver<RouteCheck>,
) -> io::Result<()> {
    // Keep network tasks disabled until the host provides a valid route.
    let mut route = route::proxy(host.network().await).ok();
    let (mut child, mut input) = spawn_worker(worker, route.as_ref().and_then(|v| v.as_deref()))?;
    let cfg = rx.borrow_and_update().clone();
    send_options(&mut input, &cfg, route.is_some()).await?;
    loop {
        tokio::select! {
            _ = child.wait() => return Err(io::Error::other("процесс воспроизведения завершился")),
            changed = rx.changed() => {
                if changed.is_err() { break; }
                let cfg = rx.borrow_and_update().clone();
                send_options(&mut input, &cfg,route.is_some()).await?;
            }
            _ = tokio::time::sleep(Duration::from_secs(15)), if route.is_none() => {
                if let Ok(restored)=route::proxy(host.network().await){
                    drop(input);
                    if tokio::time::timeout(Duration::from_secs(3),child.wait()).await.is_err(){child.kill().await?;}
                    (child,input)=spawn_worker(worker,restored.as_deref())?;
                    route=Some(restored);
                    let cfg=rx.borrow_and_update().clone();
                    send_options(&mut input,&cfg,true).await?;
                }
            }
            Some(reply) = checks.recv() => {
                if reply.is_closed(){continue}
                let wanted = match route::proxy(host.network().await) {
                    Ok(wanted) => wanted,
                    Err(e) => {
                      route=None;
                      let cfg=rx.borrow().clone();
                      send_options(&mut input,&cfg,false).await?;
                      let _ = reply.send(Err(e));continue;
                    }
                };
                if route.as_ref()!=Some(&wanted) {
                    route=Some(wanted.clone());
                    drop(input);
                    if tokio::time::timeout(Duration::from_secs(3), child.wait()).await.is_err() {
                        child.kill().await?;
                    }
                    let _ = std::fs::remove_file(SOCKET);
                    let proxy = wanted;
                    (child, input) = spawn_worker(worker, proxy.as_deref())?;
                    let cfg = rx.borrow_and_update().clone();
                    send_options(&mut input, &cfg,route.is_some()).await?;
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
        let callbacks = host.clone();
        tokio::spawn(async move {
            // Let the host see a failed plugin instead of a dead worker.
            if let Err(err) = supervise(&worker, host, &mut rx, &mut checks).await {
                eprintln!("full-music: {err}");
                std::process::exit(1);
            }
        });
        Ok(Box::new(FullMusic(tx, check, Arc::default(), callbacks)))
    })
    .await
}

#[cfg(test)]
mod tests {
    #[test]
    fn profile_from_link_or_name() {
        for text in [
            "some-one",
            " https://soundcloud.com/Some-One ",
            "soundcloud.com/some-one/likes?x=1",
            "https://m.soundcloud.com/some-one#a",
        ] {
            assert_eq!(super::profile(text), "some-one", "{text}");
        }
        assert_eq!(super::profile(""), "");
        assert_eq!(
            super::profile("https://elsewhere.test/soundcloud.com/other"),
            ""
        );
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
    let query = args["query"].as_str().unwrap_or("").trim();
    match op {
        "resume_saved" => {
            Ok(json!({"Action":"play","Mode":"playlist","ID":"saved","Provider":true}))
        }
        "search" | "library" | "playlist_items" => Ok(
            json!({"Action":op,"Mode":args["type"],"Query":query,"ID":args["id"],"Offset":args["offset"],"Limit":args["limit"],"Provider":true}),
        ),
        "play_id" | "play_playlist" | "enqueue"
            if op != "enqueue" || args["id"].as_str().is_some_and(|s| !s.is_empty()) =>
        {
            let playlist = op == "play_playlist";
            let action = if op == "enqueue" || args["queue"] == true {
                "enqueue"
            } else {
                "play"
            };
            Ok(
                json!({"Action":action,"Mode":if playlist{"playlist"}else{"id"},"ID":args["id"],"Query":query,"Index":args["index"],"Shuffle":args["shuffle"]==true,"Provider":true}),
            )
        }
        "queue_play" | "queue_move" | "unqueue" => {
            if args["index"].as_u64().is_none()
                || args["expected"].as_str().is_none()
                || op == "queue_move"
                    && (args["to"].as_u64().is_none() || args["target"].as_str().is_none())
            {
                return Err("Обновите очередь.".into());
            }
            Ok(
                json!({"Action":op,"Index":args["index"],"To":args["to"],"Provider":true,"Expected":args["expected"],"Target":args["target"]}),
            )
        }
        "radio" | "related" => Ok(json!({"Action":op,"On":args["on"].as_bool().unwrap_or(true)})),
        "like" => Ok(json!({"Action":"like","ID":args["id"],"On":args["liked"]})),
        "play" | "propose" | "play_liked" | "enqueue" => {
            let mut r = if op == "play_liked" || args["autoplay"] == true {
                if args["queue"] == true {
                    return Err("Запусти лайки отдельно от текущей очереди.".into());
                }
                json!({"Action":"likes"})
            } else {
                if query.is_empty() || query.len() > 512 {
                    return Err("Уточни название или исполнителя.".into());
                }
                let mut r = voice::play(query, args["count"].as_u64());
                if op == "enqueue" || args["queue"] == true {
                    if r["Action"] == "next" {
                        return Err("Для перехода по очереди выберите «Следующий трек».".into());
                    }
                    r["Action"] = json!("enqueue");
                }
                r
            };
            r["Index"] = args["index"].clone();
            r["Shuffle"] = json!(args["shuffle"] == true);
            r["Provider"] = json!(true);
            Ok(r)
        }
        "state" | "snapshot" | "pause" | "resume" | "stop" | "account" | "next" | "prev" => {
            Ok(json!({"Action":op}))
        }
        "shuffle" | "repeat" => Ok(
            json!({"Action":op,"On":args["on"].as_bool().unwrap_or(!matches!(args["mode"].as_str(),Some("off"|"none")))}),
        ),
        "seek" => Ok(json!({"Action":"seek","Seconds":args["delta"],"Absolute":args["abs"]==true})),
        _ => Err("Операция не поддерживается в SoundCloud.".into()),
    }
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

#[cfg(test)]
mod queue_tests {
    use super::*;
    #[test]
    fn speaker_and_library() {
        let cfg = Options::read(
            json!({"profiles":"Иван=ivan-sc,kat=kat-sc","profile":"default-sc"})
                .as_object()
                .unwrap(),
        );
        assert_eq!(
            cfg.identity(&json!({"args":{"speaker":{"name":"иван","confident":true}}}))
                .0,
            "ivan-sc"
        );
        assert_eq!(
            cfg.identity(&json!({"args":{"speaker":{"name":"Иван","confident":false}}}))
                .0,
            "default-sc"
        );
        assert_eq!(cfg.identity(&json!({"profile":"kat"})).0, "kat-sc");
        for (op, args, mode) in [
            ("play_id", json!({"id":"77"}), "id"),
            ("play_playlist", json!({"id":"17"}), "playlist"),
            ("enqueue", json!({"id":"18"}), "id"),
            (
                "search",
                json!({"type":"playlist","query":"Test"}),
                "playlist",
            ),
        ] {
            let out = music_request(&json!({"op":op,"args":args})).unwrap();
            assert_eq!(out["Mode"], mode);
        }
        assert!(music_request(&json!({"op":"unqueue","args":{"index":0}})).is_err());
        assert_eq!(
            voice::parse("Включи в Саундклауде мою волну").unwrap()["Mode"],
            "wave"
        );
        assert_eq!(voice::parse("Продолжи Саундклауд").unwrap()["ID"], "saved");
        assert_eq!(
            voice::parse("Включи плейлист в Саундклауде рок").unwrap()["Query"],
            "рок"
        );
    }
    #[test]
    fn manifest_and_queue_protocol() {
        let m: Value = serde_json::from_str(include_str!("../plugin.json")).unwrap();
        assert_eq!(m["api"], 2);
        assert_eq!(m["version"], env!("CARGO_PKG_VERSION"));
        assert!(m["command_prefixes"].as_array().unwrap().len() <= 32);
        let r = voice::parse("Включи в Саундклауде пять песен Кино").unwrap();
        assert_eq!(r["Count"], 5);
        assert_eq!(r["Query"], "кино");
        assert_eq!(voice::play("АК-47", None)["Count"], 1);
        assert_eq!(voice::play("Artist", Some(99))["Count"], 10);
        assert_eq!(
            music_request(&json!({"op":"play","args":{"query":"Музыка","autoplay":true}})).unwrap()
                ["Action"],
            "likes"
        );
        assert_eq!(
            music_request(&json!({"op":"play","args":{"query":"Example","queue":true}})).unwrap()["Action"],
            "enqueue"
        );
        assert!(voice::parse("Включи мою волну").is_none());
    }
    #[tokio::test]
    async fn stop_supersedes_start_during_route_check() {
        let (tx, mut rx) = mpsc::channel(1);
        let serial = Arc::new(AtomicU64::new(0));
        let waiting = serial.clone();
        let task = tokio::spawn(async move {
            dispatch(
                json!({"Action":"play","Query":"test"}),
                &tx,
                waiting,
                std::time::Instant::now(),
            )
            .await
        });
        let reply = rx.recv().await.unwrap();
        serial.fetch_add(1, Ordering::SeqCst);
        reply.send(Ok(())).unwrap();
        assert_eq!(task.await.unwrap().unwrap_err(), "Запрос отменён.");
    }
}
