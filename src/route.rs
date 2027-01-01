//! Маршрут сети, который ядро выдаёт плагину с правом `network`.
use jarvis_plugin_sdk::Value;

/// `{}` значит напрямую, `{socks,user,pass}` через VPN колонки, `{error}` значит VPN включён, но не готов.
pub fn proxy(reply: Result<Value, String>) -> Result<Option<String>, String> {
    let route = reply.map_err(|e| format!("Не узнал маршрут VPN: {e}"))?;
    if let Some(error) = route["error"].as_str().filter(|e| !e.is_empty()) {
        return Err(format!("VPN колонки не готов: {error}"));
    }
    let Some(address) = route["socks"].as_str() else {
        return Ok(None);
    };
    let local = address
        .parse::<std::net::SocketAddr>()
        .is_ok_and(|a| a.ip().is_loopback() && a.port() != 0);
    if !local {
        return Err("Неверный адрес VPN колонки".into());
    }
    let part = |key: &str| encode(route[key].as_str().unwrap_or(""));
    Ok(Some(format!(
        "socks5://{}:{}@{address}",
        part("user"),
        part("pass")
    )))
}

fn encode(text: &str) -> String {
    text.bytes()
        .map(|b| {
            if b.is_ascii_alphanumeric() {
                (b as char).to_string()
            } else {
                format!("%{b:02X}")
            }
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use jarvis_plugin_sdk::json;

    #[test]
    fn reads_every_kind_of_route() {
        assert_eq!(proxy(Ok(json!({}))), Ok(None));
        assert_eq!(
            proxy(Ok(
                json!({"socks":"127.0.0.1:41857","user":"u","pass":"a/b@c"})
            )),
            Ok(Some("socks5://u:a%2Fb%40c@127.0.0.1:41857".into()))
        );
        assert!(
            proxy(Ok(json!({"error":"плагин VPN запускается"})))
                .unwrap_err()
                .contains("запускается")
        );
        assert!(proxy(Ok(json!({"socks":"8.8.8.8:1080"}))).is_err());
        assert!(proxy(Err("нет права".into())).is_err());
    }
}
