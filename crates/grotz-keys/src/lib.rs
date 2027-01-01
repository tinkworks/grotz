//! The keys of grotz's tenants, and the list of those that no longer work.
//!
//! A tenant is a repository, `owner/repo`. Nothing is stored for it: its key is derived from one root secret,
//! `GROTZ_ROOT`, and its name, and `GROTZ_REVOKED` lists the exceptions. The proxy has the same rules in Go
//! (`proxy/tenant.go`): a change here must be one there too.
//!
//! ```
//! use grotz_keys::{Revoked, Root, Tenant};
//!
//! let root = Root::new("0123456789abcdef0123456789abcdef")?;
//! let revoked: Revoked = "acme/app=1,acme/old".parse()?;
//!
//! let app: Tenant = "acme/app".parse()?;
//! let generation = revoked.generation(&app).expect("not revoked");
//! assert_eq!(root.key(&app, generation).expose(), "bed835bc069bf21c5989ccb974b1fdded969eb70b476bddc74629a466392bd44");
//! assert_eq!(revoked.generation(&"acme/old".parse()?), None);
//! # Ok::<(), grotz_keys::Invalid>(())
//! ```

use std::collections::BTreeMap;
use std::fmt;
use std::str::FromStr;

use ring::hmac;

/// What a key is made from, before the tenant's name. Another version here changes every tenant's key.
const KEY_CONTEXT: &str = "grotz-key/v1/";

/// The shortest root, in bytes.
const MIN_ROOT: usize = 32;

/// The longest name of a tenant, in bytes.
const MAX_TENANT: usize = 200;

/// Why something isn't a tenant, a generation, a root or a list. It never repeats the text, which may be a secret in
/// the wrong place.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Invalid(String);

impl fmt::Display for Invalid {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for Invalid {}

/// A repository, `owner/repo`, both of letters, digits, `.`, `_` and `-`. Upper and lower case are different tenants.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Tenant(String);

impl Tenant {
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl FromStr for Tenant {
    type Err = Invalid;

    fn from_str(name: &str) -> Result<Self, Invalid> {
        let part = |p: &str| !p.is_empty() && p.bytes().all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b));
        match name.split_once('/') {
            Some((owner, repo)) if name.len() <= MAX_TENANT && part(owner) && part(repo) => Ok(Self(name.to_owned())),
            _ => Err(Invalid(format!("a tenant is owner/repo, each of letters, digits, ., _ and - (at most {MAX_TENANT})"))),
        }
    }
}

impl fmt::Display for Tenant {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

/// Which of a tenant's keys: 0 is the first, and each new key is of the next one.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Generation(u32);

impl Generation {
    pub const FIRST: Self = Self(0);
    /// The proxy reads 32 bits with a sign.
    const LAST: u32 = i32::MAX.cast_unsigned();

    /// The one after this, unless this is the last that the proxy can read.
    #[must_use]
    pub fn next(self) -> Option<Self> {
        (self.0 < Self::LAST).then(|| Self(self.0 + 1))
    }
}

impl FromStr for Generation {
    type Err = Invalid;

    /// Only the plain form: no sign, no zeros in front.
    fn from_str(number: &str) -> Result<Self, Invalid> {
        let plain = number.bytes().all(|b| b.is_ascii_digit()) && (number == "0" || !number.starts_with('0'));
        let parsed = if plain { number.parse().ok().filter(|n| *n <= Self::LAST) } else { None };
        parsed.map(Self).ok_or_else(|| Invalid("not a generation".to_owned()))
    }
}

impl fmt::Display for Generation {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.0.fmt(f)
    }
}

/// The root secret, as the key of the HMAC: never shown, never returned.
#[derive(Clone)]
pub struct Root(hmac::Key);

impl Root {
    /// At least 32 bytes, with no spaces around them.
    pub fn new(secret: &str) -> Result<Self, Invalid> {
        if secret.len() < MIN_ROOT || secret.trim() != secret {
            return Err(Invalid(format!("a root has at least {MIN_ROOT} characters, with no spaces around them")));
        }
        Ok(Self(hmac::Key::new(hmac::HMAC_SHA256, secret.as_bytes())))
    }

    /// The key of one generation of a tenant. A name has no `#`, so no two keys are made from the same text.
    pub fn key(&self, tenant: &Tenant, generation: Generation) -> Key {
        if generation == Generation::FIRST { self.derive(tenant.as_str()) } else { self.derive(&format!("{tenant}#{generation}")) }
    }

    fn derive(&self, name: &str) -> Key {
        use fmt::Write;
        let tag = hmac::sign(&self.0, format!("{KEY_CONTEXT}{name}").as_bytes());
        let mut hex = String::with_capacity(64);
        for byte in tag.as_ref() {
            let _ = write!(hex, "{byte:02x}");
        }
        Key(hex)
    }
}

impl fmt::Debug for Root {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Root(<redacted>)")
    }
}

/// A tenant's key, in lower-case hex: the value of `x-grotz-key`.
#[derive(Clone)]
pub struct Key(String);

impl Key {
    /// The key itself, for a header or for the person who asked for it.
    pub fn expose(&self) -> &str {
        &self.0
    }
}

impl fmt::Debug for Key {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Key(<redacted>)")
    }
}

/// `GROTZ_REVOKED`: `owner/repo` (no key works) and `owner/repo=N` (only the key of generation N does), with commas
/// between them. A tenant that isn't in it has the first generation.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Revoked(BTreeMap<Tenant, Option<Generation>>);

impl Revoked {
    /// The one generation whose key works, or `None` if none does.
    pub fn generation(&self, tenant: &Tenant) -> Option<Generation> {
        self.0.get(tenant).copied().unwrap_or(Some(Generation::FIRST))
    }

    /// From now on only the key of `generation` works, or none.
    pub fn set(&mut self, tenant: Tenant, generation: Option<Generation>) {
        if generation == Some(Generation::FIRST) {
            self.0.remove(&tenant);
        } else {
            self.0.insert(tenant, generation);
        }
    }
}

impl FromStr for Revoked {
    type Err = Invalid;

    /// The whole list or nothing: an entry that got lost would let a revoked key work again.
    fn from_str(list: &str) -> Result<Self, Invalid> {
        let mut revoked = BTreeMap::new();
        if list.is_empty() {
            return Ok(Self(revoked));
        }
        for (i, item) in list.split(',').enumerate() {
            let wrong = |what: &str| Invalid(format!("entry {} {what}", i + 1));
            let (name, number) = item.split_once('=').map_or((item, None), |(name, number)| (name, Some(number)));
            let tenant = name.parse().map_err(|_| wrong("is not owner/repo or owner/repo=N"))?;
            let generation = number.map(str::parse).transpose().map_err(|_| wrong("has no proper generation after the ="))?;
            if revoked.insert(tenant, generation).is_some() {
                return Err(wrong("names a tenant a second time"));
            }
        }
        Ok(Self(revoked))
    }
}

impl fmt::Display for Revoked {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        for (i, (tenant, generation)) in self.0.iter().enumerate() {
            let comma = if i == 0 { "" } else { "," };
            write!(f, "{comma}{tenant}")?;
            if let Some(generation) = generation {
                write!(f, "={generation}")?;
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tear_pbt::prelude::*;

    const ROOT: &str = "0123456789abcdef0123456789abcdef";

    /// RFC 4231, test cases 1, 2 and 6: the primitive is HMAC-SHA256.
    #[test]
    fn hmac_sha256_is_the_one_of_rfc_4231() {
        for (key, message, want) in [
            (&[0x0b; 20][..], "Hi There", [0xb0, 0x34, 0x4c, 0x61, 0xd8, 0xdb, 0x38, 0x53]),
            (b"Jefe", "what do ya want for nothing?", [0x5b, 0xdc, 0xc1, 0x46, 0xbf, 0x60, 0x75, 0x4e]),
            // A key longer than a block.
            (&[0xaa; 131], "Test Using Larger Than Block-Size Key - Hash Key First", [0x60, 0xe4, 0x31, 0x59, 0x1e, 0xe0, 0xb6, 0x7f]),
        ] {
            let tag = hmac::sign(&hmac::Key::new(hmac::HMAC_SHA256, key), message.as_bytes());
            assert_eq!(tag.as_ref()[..8], want, "{message}");
        }
    }

    /// As `printf %s MESSAGE | openssl dgst -sha256 -hmac ROOT` has them, for roots shorter than a block, as long and longer.
    #[test]
    fn keys_are_openssls_for_roots_of_any_length() {
        for (root, key) in [
            ("throwaway-key-of-32-characters!!".to_owned(), "16dfb8daf98c35b4b3c9512b46728abec737ed7ff51df652ce7396ce75d3a942"),
            ("k".repeat(64), "431a0d8ac613046036caf4465b8b3890750f0329c8b8c26975cd5b05e13c33ef"),
            ("L~\"".repeat(40), "b2cb1d44a4951e3a409cd570dc121606353e0ccad23328ee9a363933966aaaba"),
        ] {
            assert_eq!(Root::new(&root).unwrap().key(&"a/b".parse().unwrap(), Generation::FIRST).expose(), key);
        }
    }

    /// Computed apart from this code, with Python's `hmac` and `hashlib`. The first is the vector of mek
    /// (`crates/mek-machines/src/grotz.rs`), from when a tenant was an app.
    #[test]
    fn keys_are_those_that_others_derive() {
        let root = Root::new(ROOT).unwrap();
        assert_eq!(root.derive("grotz-acme").expose(), "2386795e57849a7012d0e7a38a864a24eed3506cd2a8c6b24757edfb03f9c3c0");
        for (generation, key) in [
            ("0", "43c96937ee30487729b26a585c39e3c9b47a9b3dc5512d1a0cb2e87ba91dd7c0"),
            ("1", "bed835bc069bf21c5989ccb974b1fdded969eb70b476bddc74629a466392bd44"),
            ("12", "83880c218f7c8454f1cc1ce018d3e6631a908da6c9775e6a868069ff0e3d36ee"),
        ] {
            assert_eq!(root.key(&"acme/app".parse().unwrap(), generation.parse().unwrap()).expose(), key);
        }
    }

    #[test]
    fn a_root_is_long_enough_and_has_no_spaces_around_it() {
        for bad in ["", "short", "0123456789abcdef0123456789abcde ", "0123456789abcdef0123456789abcdef\n"] {
            assert!(Root::new(bad).is_err(), "{bad:?}");
        }
    }

    #[test]
    fn names_of_tenants() {
        for good in ["a/b", "Acme/x.y_z-1", "../..", &format!("a/{}", "b".repeat(198))] {
            assert_eq!(good.parse::<Tenant>().unwrap().as_str(), good);
        }
        for bad in
            ["", "a", "/", "a/", "/b", "a/b/c", "a b/c", "a/é", "a/b=1", "a/b,c/d", "a/b#1", "a/b\n", &format!("a/{}", "b".repeat(199))]
        {
            assert!(bad.parse::<Tenant>().is_err(), "{bad:?}");
        }
    }

    #[test]
    fn a_malformed_list_is_refused_whole() {
        for bad in [
            ",",
            "a/b,",
            "a",
            "a/b=",
            "a/b=-1",
            "a/b=+1",
            "a/b=01",
            "a/b=1=2",
            "a/b=2147483648",
            "a/b, c/d",
            "a/b,a/b",
            "a/b,a/b=1",
            "a/b\n",
        ] {
            assert!(bad.parse::<Revoked>().is_err(), "{bad:?}");
        }
        assert!("a/b=2147483647".parse::<Revoked>().unwrap().generation(&"a/b".parse().unwrap()).unwrap().next().is_none());
    }

    #[test]
    fn who_is_not_in_the_list_has_the_first_generation() {
        let revoked: Revoked = "a/b,c/d=3,e/f=0".parse().unwrap();
        let of = |name: &str| revoked.generation(&name.parse().unwrap()).map(|g| g.to_string());
        assert_eq!([of("a/b"), of("c/d"), of("e/f"), of("g/h")], [None, Some("3".into()), Some("0".into()), Some("0".into())]);
    }

    #[test]
    fn nothing_secret_is_in_debug_output_or_errors() {
        let root = Root::new(ROOT).unwrap();
        let key = root.key(&"acme/app".parse().unwrap(), Generation::FIRST);
        let errors = [ROOT.parse::<Revoked>().unwrap_err(), ROOT.parse::<Tenant>().unwrap_err(), Root::new(&ROOT[1..]).unwrap_err()];
        let shown = format!("{root:?} {key:?} {errors:?}");
        assert!(!shown.contains(&ROOT[1..]) && !shown.contains(key.expose()), "{shown}");
    }

    /// A list that is written is read back the same, whatever is in it.
    #[test]
    fn a_list_survives_being_written() {
        let entry = gens::tuple((gens::constant_from((0..20).collect::<Vec<u32>>()), gens::constant_from((0..6).collect::<Vec<u32>>())));
        property(gens::vec(entry, 0..=12), |_cx, entries: Vec<(u32, u32)>| {
            let mut revoked = Revoked::default();
            for (name, generation) in entries {
                let generation = generation.checked_sub(1).map(Generation);
                let tenant: Tenant = format!("o/r{name}").parse().unwrap();
                revoked.set(tenant.clone(), generation);
                prop_assert_eq!(revoked.generation(&tenant), generation);
            }
            prop_assert_eq!(revoked.to_string().parse::<Revoked>().unwrap(), revoked);
        })
        .runs(500)
        .failure_dir("none")
        .check();
    }
}
