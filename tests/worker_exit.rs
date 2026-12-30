use std::thread::sleep;
use std::{
    fs,
    io::{Read, Write},
    process::{Command, Stdio},
    time::{Duration, Instant},
};

#[test]
fn broken_worker_pipe_terminates_plugin() {
    let dir = std::env::temp_dir().join(format!("full-music-worker-test-{}", std::process::id()));
    fs::create_dir(&dir).unwrap();
    let exe = dir.join("full-music");
    fs::copy(env!("CARGO_BIN_EXE_full-music"), &exe).unwrap();
    fs::write(
        dir.join("music-worker"),
        "#!/bin/sh\nread settings\nexec 0<&-\n: >ready\nexec /bin/sleep 8\n",
    )
    .unwrap();
    let mut plugin = Command::new(exe)
        .current_dir(&dir)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    let mut input = plugin.stdin.take().unwrap();
    let mut send = |frame: &[u8]| {
        input
            .write_all(&(frame.len() as u32).to_le_bytes())
            .unwrap();
        input.write_all(frame).unwrap();
    };
    send(br#"{"id":1,"method":"init","params":{"api":2}}"#);
    // Первый запрос плагина к ядру: маршрут сети.
    send(br#"{"id":1,"result":{}}"#);
    let mut out = plugin.stdout.take().unwrap();
    let mut header = [0; 4];
    out.read_exact(&mut header).unwrap();
    let mut reply = vec![0; u32::from_le_bytes(header) as usize];
    out.read_exact(&mut reply).unwrap();
    let deadline = Instant::now() + Duration::from_secs(5);
    while !dir.join("ready").exists() && Instant::now() < deadline {
        sleep(Duration::from_millis(20));
    }
    let ready = dir.join("ready").exists();
    if ready {
        send(br#"{"id":2,"method":"configure","params":{"lights":false}}"#);
    }
    let deadline = Instant::now() + Duration::from_secs(3);
    let result = loop {
        let status = plugin.try_wait().unwrap();
        if status.is_some() || Instant::now() >= deadline {
            break status;
        }
        sleep(Duration::from_millis(20));
    };
    if result.is_none() {
        let _ = plugin.kill();
        let _ = plugin.wait();
    }
    fs::remove_dir_all(dir).unwrap();
    assert!(ready && result.is_some_and(|s| s.code() == Some(1)));
}
