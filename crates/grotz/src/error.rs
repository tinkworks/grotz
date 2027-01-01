//! What a command that failed says.

use std::fmt;

pub(crate) type Result<T, E = Error> = std::result::Result<T, E>;

/// Why a command stopped. Nothing in it is secret: what `fly` said is blotted before it gets here.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Error {
    /// What the program that failed printed.
    said: String,
    why: String,
}

impl Error {
    pub(crate) fn new(why: impl Into<String>) -> Self {
        Self { said: String::new(), why: why.into() }
    }

    /// `why` is what it means; `said` is shown before it, as it is.
    pub(crate) fn saying(said: String, why: impl Into<String>) -> Self {
        Self { said, why: why.into() }
    }

    /// The same failure, with what it means for who reads it after what was said.
    pub(crate) fn meaning(self, why: impl Into<String>) -> Self {
        let said = if self.said.is_empty() { self.why } else { self.said };
        Self { said, why: why.into() }
    }

    /// The same failure, with what it means after all that it says already.
    pub(crate) fn and(self, why: impl Into<String>) -> Self {
        let said = if self.said.is_empty() { self.why } else { format!("{}\n{}", self.said, self.why) };
        Self { said, why: why.into() }
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if !self.said.is_empty() {
            writeln!(f, "{}", self.said)?;
        }
        write!(f, "grotz: {}", self.why)
    }
}
