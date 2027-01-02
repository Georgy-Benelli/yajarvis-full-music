//! Ядро сначала отвечает «напрямую», а перед песней выдаёт VPN: обработчик должен перезапуститься с прокси.
use std::{
    fs,
    io::{Read, Write},
    process::{Command, Stdio},
};

const WORKER: &str = r#"#!/usr/bin/env python3
import os, socket, sys
sys.stdin.readline()
open("starts", "a").write(os.environ.get("HTTPS_PROXY", "direct") + "\n")
if os.path.exists("soundcloud.sock"): os.remove("soundcloud.sock")
s = socket.socket(socket.AF_UNIX); s.bind("soundcloud.sock"); s.listen(); s.settimeout(0.1)
import select
while True:
    if select.select([sys.stdin], [], [], 0)[0] and not sys.stdin.readline(): break
    try: c, _ = s.accept()
    except socket.timeout: continue
    if c.recv(4096): c.sendall('{"message":"Включаю","state":{"active":true,"playing":true,"mixed":true,"cur":{"ID":"42"}}}'.encode())
    c.close()
"#;

#[test]
fn song_request_moves_worker_to_vpn() {
    let dir = std::env::temp_dir().join(format!("full-music-vpn-test-{}", std::process::id()));
    fs::create_dir(&dir).unwrap();
    let exe = dir.join("full-music");
    fs::copy(env!("CARGO_BIN_EXE_full-music"), &exe).unwrap();
    fs::write(dir.join("music-worker"), WORKER).unwrap();
    let mut plugin = Command::new(exe)
        .current_dir(&dir)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    let mut input = plugin.stdin.take().unwrap();
    let mut out = plugin.stdout.take().unwrap();
    let mut send = |frame: String| {
        input
            .write_all(&(frame.len() as u32).to_le_bytes())
            .unwrap();
        input.write_all(frame.as_bytes()).unwrap();
    };
    let mut read = || {
        let mut header = [0; 4];
        out.read_exact(&mut header).unwrap();
        let mut frame = vec![0; u32::from_le_bytes(header) as usize];
        out.read_exact(&mut frame).unwrap();
        String::from_utf8(frame).unwrap()
    };
    let vpn = r#"{"socks":"127.0.0.1:41857","user":"u","pass":"p"}"#;
    send(r#"{"id":1,"method":"init","params":{"api":2,"settings":{"soundcloud":true}}}"#.into());
    let (mut routes, mut answers, mut started) = (0, 0, 0);
    let mut accepted = 0;
    while answers < 2 {
        let frame = read();
        let event: serde_json::Value = serde_json::from_str(&frame).unwrap();
        if event["method"] == "music.state" {
            assert_eq!(event["params"]["mixed"], true);
            assert_eq!(event["params"]["cur"]["ID"], "42");
            accepted += 1;
            send(serde_json::json!({"id":event["id"],"result":null}).to_string());
            continue;
        }
        if frame.contains(r#""method":"network""#) {
            let id: String = frame
                .split(r#""id":"#)
                .nth(1)
                .unwrap()
                .chars()
                .take_while(char::is_ascii_digit)
                .collect();
            send(format!(
                r#"{{"id":{id},"result":{}}}"#,
                if routes == 0 { "{}" } else { vpn }
            ));
            routes += 1;
        } else if frame.contains("tools") {
            for id in [2, 3] {
                send(format!(
                    r#"{{"id":{id},"method":"tool","params":{{"name":"soundcloud_play","arguments":{{"query":"tycho awake"}}}}}}"#
                ));
            }
        } else {
            assert!(
                frame.contains("Включаю") || frame.contains("Запрос отменён"),
                "{frame}"
            );
            if frame.contains("Включаю") {
                started += 1;
            }
            answers += 1;
        }
    }
    send(r#"{"id":9,"method":"shutdown","params":null}"#.into());
    let stopped = plugin.wait().unwrap().success();
    let starts = fs::read_to_string(dir.join("starts")).unwrap();
    fs::remove_dir_all(dir).unwrap();
    assert!(stopped);
    assert!(started > 0);
    assert_eq!(accepted, started);
    // Вторая песня идёт по тому же маршруту: лишнего перезапуска быть не должно.
    assert_eq!(starts, "direct\nsocks5://u:p@127.0.0.1:41857\n");
}
