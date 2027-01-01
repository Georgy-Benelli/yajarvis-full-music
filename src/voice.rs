use jarvis_plugin_sdk::{Value, json};
pub fn parse(text: &str) -> Option<Value> {
    let s = text.to_lowercase().replace('ё', "е");
    let words: Vec<&str> = s.split_whitespace().collect();
    if words.iter().any(|w| {
        matches!(
            w.trim_matches(|c: char| !c.is_alphanumeric()),
            "youtube"
                | "ютуб"
                | "ютубе"
                | "яндекс"
                | "яндексе"
                | "spotify"
                | "спотифай"
                | "телевизор"
                | "apple"
                | "алиса"
        )
    }) {
        return None;
    }
    if words.first() == Some(&"останови")
        && words.len() == 2
        && matches!(words[1], "soundcloud" | "саундклауд")
    {
        return Some(json!({"Action":"stop"}));
    }
    if words.first() == Some(&"перемотай")
        && words.len() > 2
        && matches!(words[1], "soundcloud" | "саундклауд")
    {
        return Some(
            json!({"Action":"phrase","Query":format!("перемотай {}",words[2..].join(" "))}),
        );
    }
    if words.len() < 3
        || !matches!(words[0], "включи" | "поставь" | "сыграй" | "запусти")
        || !matches!(words[1], "песню" | "трек" | "композицию" | "музыку")
    {
        return None;
    }
    Some(json!({"Action":"play","Query":words[2..].join(" ")}))
}
pub fn reply(result: Result<Value, String>) -> Value {
    match result {
        Err(e) => json!({"status":"failed","answer":e}),
        Ok(v) => {
            let error = v["error"].as_str().filter(|s| !s.is_empty());
            let answer = error.or_else(|| v["message"].as_str()).unwrap_or("");
            if answer.is_empty() {
                return json!({"status":"failed","answer":"Нет подтверждения от SoundCloud."});
            }
            json!({"status":if error.is_some() {"failed"} else {"handled"},"answer":answer,"state":v["state"]})
        }
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn routes_only_music() {
        assert_eq!(
            parse("включи песню Tycho Awake").unwrap()["Query"],
            "tycho awake"
        );
        for s in [
            "включи свет",
            "открой ютуб",
            "включи песню в Яндексе",
            "поставь таймер",
            "выключи ночник",
            "включи песню",
        ] {
            assert!(parse(s).is_none(), "{s}");
        }
    }
    #[test]
    fn errors_are_not_success() {
        assert_eq!(reply(Ok(json!({"error":"сеть"})))["status"], "failed");
        assert_eq!(reply(Err("нет связи".into()))["status"], "failed");
    }
}
