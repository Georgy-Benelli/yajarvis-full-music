use jarvis_plugin_sdk::{Value, json};
pub fn parse(text: &str) -> Option<Value> {
    let s = text.to_lowercase().replace('ё', "е");
    let s = s.trim_matches(|c: char| " .!?".contains(c));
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
    // Эти фразы общие: если SoundCloud молчит, их разбирает помощник.
    let shared = |action: &str| Some(json!({"Action":action,"Shared":true}));
    let music = |w: &str| {
        ["трек", "песн", "музык", "композици", "лайк", "плейлист"]
            .iter()
            .any(|s| w.starts_with(s))
    };
    match words.as_slice() {
        ["останови" | "выключи", "музыку"] => return shared("stop"),
        ["следующий", "трек"]
        | ["следующая", "песня"]
        | ["включи", "следующий" | "следующую"]
        | ["включи", "следующий", "трек"]
        | ["включи", "следующую", "песню"] => return shared("next"),
        ["предыдущий", "трек"] | ["предыдущая", "песня"] => {
            return shared("prev");
        }
        [
            "включи" | "поставь",
            "в",
            "саундклауде" | "soundcloud",
            rest @ ..,
        ] if !rest.is_empty() => return Some(play(&rest.join(" "), None)),
        ["перемешай"] => return shared("shuffle"),
        ["перемешай", rest @ ..] if rest.iter().any(|w| music(w)) => {
            return shared("shuffle");
        }
        [
            "включи" | "поставь" | "запусти",
            "мои" | "мою" | "мой",
            what,
            rest @ ..,
        ] if music(what) => {
            let shuffle = rest
                .iter()
                .any(|w| w.contains("перемеш") || w.starts_with("случайн") || *w == "вразброс");
            return Some(json!({"Action":"likes","Shuffle":shuffle}));
        }
        _ => {}
    }
    if words.len() < 3
        || !matches!(words[0], "включи" | "поставь" | "сыграй" | "запусти")
        || !matches!(words[1], "песню" | "трек" | "композицию" | "музыку")
    {
        return None;
    }
    Some(play(&words[2..].join(" "), None))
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
/// Count is recognized only before a music noun. Keep artist names like АК-47 intact.
pub fn play(query: &str, count: Option<u64>) -> Value {
    let mut words = query.split_whitespace();
    let n = match words.next().unwrap_or("").to_lowercase().as_str() {
        "две" | "два" => 2,
        "три" => 3,
        "четыре" => 4,
        "пять" => 5,
        "шесть" => 6,
        "семь" => 7,
        "восемь" => 8,
        "девять" => 9,
        "десять" => 10,
        n => n.parse::<u64>().unwrap_or(0),
    };
    let noun = words.next().unwrap_or("").to_lowercase();
    let numbered = n > 0
        && matches!(
            noun.as_str(),
            "песен" | "песни" | "трека" | "треков" | "композиции" | "композиций"
        );
    let q = if numbered {
        words.collect::<Vec<_>>().join(" ")
    } else {
        query.trim().to_owned()
    };
    json!({"Action":"play","Query":q,"Count":count.unwrap_or(if numbered {n} else {1}).clamp(1,10),"ExplicitCount":count.is_some()||numbered})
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
    fn my_tracks() {
        for (s, shuffle) in [
            ("включи мои треки", false),
            ("Включи мою музыку", false),
            ("запусти мой плейлист из саундклауда", false),
            ("включи мои песни по порядку", false),
            ("включи мои треки вперемешку", true),
            ("включи мои лайки в случайном порядке", true),
            ("поставь мои треки и перемешай", true),
        ] {
            let r = parse(s).unwrap_or_else(|| panic!("{s}"));
            assert_eq!(
                (r["Action"].as_str(), r["Shuffle"].as_bool()),
                (Some("likes"), Some(shuffle)),
                "{s}"
            );
        }
        for (s, action) in [
            ("следующий трек", "next"),
            ("включи следующую песню", "next"),
            ("перемешай", "shuffle"),
            ("перемешай мои треки", "shuffle"),
            ("останови музыку", "stop"),
        ] {
            let r = parse(s).unwrap_or_else(|| panic!("{s}"));
            assert_eq!(
                (r["Action"].as_str(), r["Shared"].as_bool()),
                (Some(action), Some(true)),
                "{s}"
            );
        }
        for s in [
            "включи мои лампы",
            "перемешай тесто",
            "включи мои треки в яндексе",
            "следующий урок",
            "включи мой пылесос",
        ] {
            assert!(parse(s).is_none(), "{s}");
        }
    }
    #[test]
    fn errors_are_not_success() {
        assert_eq!(
            reply(Ok(json!("Не получилось включить SoundCloud: сеть")))["status"],
            "failed"
        );
        assert_eq!(reply(Err("нет связи".into()))["status"], "failed");
    }
}
