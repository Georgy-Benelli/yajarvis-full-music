use jarvis_plugin_sdk::{Value,json};
pub fn parse(text: &str) -> Option<Value> {
 let s=text.to_lowercase().replace('ё',"е");
 let words:Vec<&str>=s.split_whitespace().collect();
 if words.iter().any(|w| matches!(w.trim_matches(|c:char| !c.is_alphanumeric()),"youtube"|"ютуб"|"ютубе"|"яндекс"|"яндексе"|"spotify"|"спотифай"|"телевизор"|"apple"|"алиса")) {return None;}
 if words.first()==Some(&"останови") && words.len()==2 && matches!(words[1],"soundcloud"|"саундклауд") {return Some(json!({"Action":"stop"}));}
 if words.first()==Some(&"перемотай") && words.len()>2 && matches!(words[1],"soundcloud"|"саундклауд") {return Some(json!({"Action":"phrase","Query":format!("перемотай {}",words[2..].join(" "))}));}
 if words.len()<3 || !matches!(words[0],"включи"|"поставь"|"сыграй"|"запусти") || !matches!(words[1],"песню"|"трек"|"композицию"|"музыку") {return None;}
 Some(json!({"Action":"play","Query":words[2..].join(" ")}))
}
pub fn reply(result:Result<Value,String>)->Value {
 match result {
  Err(e)=>json!({"status":"failed","answer":e}),
  Ok(v)=>{let a=v.as_str().unwrap_or("");let failed=a.is_empty() || a.starts_with("Не получилось") || a=="Запрос отменён." || a.starts_with("Неизвестная команда"); json!({"status":if failed {"failed"} else {"handled"},"answer":a})}
 }
}
#[cfg(test)] mod tests {
 use super::*;
 #[test] fn routes_only_music() {
  assert_eq!(parse("включи песню Tycho Awake").unwrap()["Query"],"tycho awake");
  for s in ["включи свет","открой ютуб","включи песню в Яндексе","поставь таймер","выключи ночник","включи песню"] {assert!(parse(s).is_none(),"{s}");}
 }
 #[test] fn errors_are_not_success() {assert_eq!(reply(Ok(json!("Не получилось включить SoundCloud: сеть")))["status"],"failed");assert_eq!(reply(Err("нет связи".into()))["status"],"failed");}
}
