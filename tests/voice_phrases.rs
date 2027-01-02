//! Фразы после «Джарвис» доходят до обработчика вместе с профилем, а чужие плагин отдаёт помощнику.
use std::{
    fs,
    io::{Read, Write},
    process::{Command, Stdio},
};

/// Играет только после «likes»; каждый запрос пишет в файл.
const WORKER: &str = r#"#!/usr/bin/env python3
import json, os, select, socket, sys
sys.stdin.readline()
s = socket.socket(socket.AF_UNIX); s.bind("soundcloud.sock"); s.listen(); s.settimeout(0.1)
playing = False
while True:
    if select.select([sys.stdin], [], [], 0)[0] and not sys.stdin.readline(): break
    try: c, _ = s.accept()
    except socket.timeout: continue
    r = json.loads(c.recv(4096)); open("requests", "a").write(json.dumps(r, sort_keys=True) + "\n")
    if r["Action"] == "likes": playing, answer = True, "Включаю твои треки."
    elif playing: answer = "Готово: " + r["Action"]
    else: answer = "SoundCloud сейчас не играет."
    reply={"message" if playing else "error":answer}
    if playing:
        active=r["Action"]!="stop"
        reply["state"]={"active":active,"playing":active,"mixed":active,"cur":{"ID":"123"} if active else None}
    c.sendall((json.dumps(reply) + "\n").encode()); c.close()
"#;

#[test]
fn phrases_reach_worker_or_go_back() {
    let dir = std::env::temp_dir().join(format!("full-music-voice-test-{}", std::process::id()));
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
    send(r#"{"id":1,"method":"init","params":{"api":2,"settings":{"soundcloud":true,"profile":"https://soundcloud.com/Some-One"}}}"#.into());
    let cases = [
        ("следующий трек", "declined"),
        ("останови музыку", "declined"),
        ("включи мои лампы", "declined"),
        ("включи мои треки", "Включаю твои треки."),
        ("следующий трек", "Готово: next"),
        ("перемешай", "Готово: shuffle"),
        ("останови музыку", "Готово: stop"),
    ];
    let mut asked = 0;
    let mut answers = Vec::new();
    let mut published = Vec::new();
    while answers.len() < cases.len() {
        let frame = read();
        let event: serde_json::Value = serde_json::from_str(&frame).unwrap();
        if event["method"] == "music.state" {
            published.push(event["params"]["playing"].as_bool().unwrap());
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
            send(format!(r#"{{"id":{id},"result":{{}}}}"#));
            continue;
        }
        if !frame.contains("tools") {
            answers.push(frame);
        }
        if let Some((text, _)) = cases.get(asked)
            && asked == answers.len()
        {
            asked += 1;
            send(format!(
                r#"{{"id":{},"method":"voice.command","params":{{"text":"{text}"}}}}"#,
                100 + asked
            ));
        }
    }
    send(r#"{"id":99,"method":"shutdown","params":null}"#.into());
    assert!(plugin.wait().unwrap().success());
    let requests = fs::read_to_string(dir.join("requests")).unwrap();
    fs::remove_dir_all(dir).unwrap();
    for ((text, want), got) in cases.iter().zip(&answers) {
        assert!(got.contains(want), "{text}: {got}");
    }
    assert_eq!(published, vec![true, false]);
    assert_eq!(requests.lines().count(), 6, "{requests}");
    let record: serde_json::Value = serde_json::from_str(requests.lines().nth(2).unwrap()).unwrap();
    assert_eq!(record["Action"], "likes");
    assert_eq!(record["Profile"], "some-one");
    assert_eq!(record["Shuffle"], false);
    assert!(record["TimeoutMs"].as_u64().unwrap() <= 12000);
}
