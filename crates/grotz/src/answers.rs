//! What `fly ... --json` answers. An answer is read whole or not at all: one that isn't understood must stop the command,
//! and never pass for an empty one.

use std::collections::BTreeMap;

use serde_json::Value;

/// An app's machine. What it doesn't say is empty.
#[derive(Debug, Default, PartialEq, Eq)]
pub(crate) struct Machine {
    pub(crate) id: String,
    pub(crate) state: String,
    pub(crate) private_ip: String,
    pub(crate) image: String,
    env: BTreeMap<String, String>,
}

impl Machine {
    pub(crate) fn env(&self, name: &str) -> &str {
        self.env.get(name).map_or("", String::as_str)
    }

    /// Without the digest, which not every command adds.
    pub(crate) fn image_name(&self) -> &str {
        without_digest(&self.image)
    }
}

pub(crate) fn without_digest(image: &str) -> &str {
    image.split_once('@').map_or(image, |(name, _)| name)
}

#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Volume {
    pub(crate) name: String,
    pub(crate) gigabytes: u64,
}

/// An address by which an app is reached.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Address {
    pub(crate) private: bool,
    pub(crate) address: String,
}

/// An app in the list of those that this account sees.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Listed {
    pub(crate) name: String,
    /// The short name of its organization, if the answer has one.
    pub(crate) organization: Option<String>,
}

pub(crate) fn apps(json: &str) -> Option<Vec<Listed>> {
    list(json, |app| {
        let organization = app.get("Organization").or_else(|| app.get("organization")).and_then(|of| field(of, "slug"));
        Some(Listed { name: field(app, "name")?, organization: organization.filter(|slug| !slug.is_empty()) })
    })
}

/// The names in a list of secrets.
pub(crate) fn names(json: &str) -> Option<Vec<String>> {
    list(json, |item| field(item, "name"))
}

pub(crate) fn machines(json: &str) -> Option<Vec<Machine>> {
    list(json, |machine| {
        let text = |value: &Value| if value.is_null() { Some(String::new()) } else { value.as_str().map(str::to_owned) };
        let config = &machine["config"];
        let env = match &config["env"] {
            Value::Null => BTreeMap::new(),
            env => env.as_object()?.iter().map(|(name, value)| Some((name.clone(), value.as_str()?.to_owned()))).collect::<Option<_>>()?,
        };
        Some(Machine {
            id: field(machine, "id").filter(|id| !id.is_empty())?,
            state: text(&machine["state"])?,
            private_ip: text(&machine["private_ip"])?,
            image: text(&config["image"])?,
            env,
        })
    })
}

/// The volumes, but for those that are being destroyed.
pub(crate) fn volumes(json: &str) -> Option<Vec<Volume>> {
    let all = list(json, |volume| {
        let state = volume["state"].as_str().unwrap_or_default();
        let name = field(volume, "name").filter(|name| name.bytes().all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b)))?;
        Some((!state.contains("destroy"), Volume { name, gigabytes: volume["size_gb"].as_u64()? }))
    })?;
    Some(all.into_iter().filter_map(|(stays, volume)| stays.then_some(volume)).collect())
}

pub(crate) fn addresses(json: &str) -> Option<Vec<Address>> {
    list(json, |ip| Some(Address { private: field(ip, "type")? == "private_v6", address: field(ip, "address")? }))
}

fn list<T>(json: &str, item: impl Fn(&Value) -> Option<T>) -> Option<Vec<T>> {
    let value: Value = serde_json::from_str(json).ok()?;
    value.as_array()?.iter().map(item).collect()
}

/// A field with text. `fly` writes the names of some answers' fields with a capital.
fn field(of: &Value, name: &str) -> Option<String> {
    let capital = name[..1].to_ascii_uppercase() + &name[1..];
    of.get(&capital).or_else(|| of.get(name))?.as_str().map(str::to_owned)
}

#[cfg(test)]
mod tests {
    use super::*;

    const NO_LISTS: [&str; 5] = ["", "null", "{}", "Error: no", "[1]"];

    #[test]
    fn names_are_read_whole_or_not_at_all() {
        assert_eq!(names("[]"), Some(vec![]));
        assert_eq!(names(r#"[{"name":"A","digest":"x"},{"Name":"B"}]"#), Some(vec!["A".to_owned(), "B".to_owned()]));
        for bad in NO_LISTS.iter().chain(&[r#"[{"name":"A"},{"digest":"x"}]"#]) {
            assert_eq!(names(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn apps_are_read_whole_or_not_at_all() {
        let json = r#"[{"Name":"a","Organization":{"Slug":"personal"}},{"name":"b","organization":{"slug":"o"}},{"Name":"c"}]"#;
        let app = |name: &str, of: Option<&str>| Listed { name: name.to_owned(), organization: of.map(str::to_owned) };
        assert_eq!(apps(json), Some(vec![app("a", Some("personal")), app("b", Some("o")), app("c", None)]));
        for bad in NO_LISTS.iter().chain(&[r#"[{"Name":"a"},{"Organization":{"Slug":"o"}}]"#]) {
            assert_eq!(apps(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn machines_are_read_whole_or_not_at_all() {
        let json = r#"[{"id":"m","state":"stopped","config":{"image":"registry/a:1@sha256:2","env":{"ROLE":"executor"}}}]"#;
        let machine = machines(json).unwrap().remove(0);
        assert_eq!((machine.image_name(), machine.env("ROLE"), machine.env("OTHER")), ("registry/a:1", "executor", ""));
        assert_eq!(machine.private_ip, "");
        assert_eq!(machines(r#"[{"id":"m"}]"#).unwrap()[0], Machine { id: "m".to_owned(), ..Machine::default() });
        for bad in
            NO_LISTS.iter().chain(&[r#"[{"state":"stopped"}]"#, r#"[{"id":"m","config":{"env":"no"}}]"#, r#"[{"id":"m","state":1}]"#])
        {
            assert_eq!(machines(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn volumes_that_go_are_not_counted_and_one_that_cannot_be_read_is_not_skipped() {
        let json = r#"[{"name":"a","size_gb":40,"state":"created"},{"name":"b","size_gb":1,"state":"pending_destroy"}]"#;
        assert_eq!(volumes(json), Some(vec![Volume { name: "a".to_owned(), gigabytes: 40 }]));
        for bad in NO_LISTS.iter().chain(&[r#"[{"name":"a"}]"#, r#"[{"size_gb":1}]"#, r#"[{"name":"a\"","size_gb":1}]"#]) {
            assert_eq!(volumes(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn addresses_are_read_whole_or_not_at_all() {
        let json = r#"[{"Type":"private_v6","Address":"fdaa::1"},{"type":"v6","address":"2a09::1"}]"#;
        let read: Vec<bool> = addresses(json).unwrap().iter().map(|a| a.private).collect();
        assert_eq!(read, [true, false]);
        for bad in NO_LISTS.iter().chain(&[r#"[{"Type":"v6"}]"#, r#"[{"Address":"::1"}]"#]) {
            assert_eq!(addresses(bad), None, "{bad:?}");
        }
    }
}
