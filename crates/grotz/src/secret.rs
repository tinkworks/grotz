//! Text that must not be shown. An app's name is one too: it is half of the address.

use std::fmt;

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
