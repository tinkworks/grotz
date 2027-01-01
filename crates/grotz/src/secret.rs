//! Text that must not be shown. An app's name is one too: it is half of the address.

use std::fmt::{self, Write as _};

use ring::rand::{SecureRandom, SystemRandom};

use crate::error::{Error, Result};

const BLOT: &str = "<redacted>";

/// It has no `Display`, and `Debug` doesn't show it, so that a message or a panic can't. Only [`Secret::expose`] gives
/// it out: to `fly`, to its own file, and to the person who asked for a key.
#[derive(Clone, PartialEq, Eq)]
pub(crate) struct Secret(String);

impl Secret {
    pub(crate) fn new(text: impl Into<String>) -> Self {
        Self(text.into())
    }

    pub(crate) fn expose(&self) -> &str {
        &self.0
    }
}

impl fmt::Debug for Secret {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(BLOT)
    }
}

/// An app's name, or `None` if `text` can't be one.
pub(crate) fn app_name(text: &str) -> Option<Secret> {
    let plain = text.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-');
    // One that begins with a dash would be an option to `fly`.
    (!text.is_empty() && !text.starts_with('-') && plain).then(|| Secret::new(text))
}

/// Random bytes, in hex.
pub(crate) fn random_hex<const BYTES: usize>() -> Result<String> {
    let mut bytes = [0; BYTES];
    SystemRandom::new().fill(&mut bytes).map_err(|_| Error::new("the system gave no random bytes"))?;
    Ok(hex(&bytes))
}

pub(crate) fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut hex, byte| {
        let _ = write!(hex, "{byte:02x}");
        hex
    })
}

/// `text` without any of `secrets`.
pub(crate) fn blot<'s>(text: &str, secrets: impl IntoIterator<Item = &'s Secret>) -> String {
    let mut secrets: Vec<&str> = secrets.into_iter().map(Secret::expose).filter(|s| !s.is_empty()).collect();
    // The longest first: one can be a part of another, and the rest of that would be left.
    secrets.sort_by_key(|s| std::cmp::Reverse(s.len()));
    secrets.into_iter().fold(text.to_owned(), |text, secret| text.replace(secret, BLOT))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_secret_that_is_part_of_another_leaves_nothing_of_it() {
        let secrets = [Secret::new("grotz-a"), Secret::new("grotz-a-long"), Secret::new("")];
        assert_eq!(blot("grotz-a-long and grotz-a", &secrets), "<redacted> and <redacted>");
    }

    #[test]
    fn debug_output_does_not_show_it() {
        assert_eq!(format!("{:?}", Some(Secret::new("sekrit"))), "Some(<redacted>)");
    }
}
