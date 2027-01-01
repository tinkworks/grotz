//! Where the files are, and what the environment asks for.

use std::env;
use std::ffi::OsString;
use std::path::PathBuf;
use std::time::Duration;

use crate::error::{Error, Result};

pub(crate) struct Settings {
    /// The name of the shared app.
    pub(crate) app: PathBuf,
    /// The root secret.
    pub(crate) root: PathBuf,
    /// Every tenant, its generation and whether it is revoked.
    pub(crate) tenants: PathBuf,
    /// The shared app's own key, `GROTZ_KEY`.
    pub(crate) key: PathBuf,
    /// The pool of executors.
    pub(crate) pool: PathBuf,
    /// A file for each tenant that has an app of its own.
    pub(crate) own: PathBuf,
    /// The command that is `fly`.
    pub(crate) fly: OsString,
    /// Restart the machine without waiting until it sleeps.
    pub(crate) now: bool,
    /// Between two looks at whether it sleeps.
    pub(crate) pause: Duration,
    /// The organization to make apps in.
    pub(crate) org: Option<String>,
    /// How many executors there may be, if it is said.
    pub(crate) max_executors: Option<usize>,
}

/// A variable's value, or `None` if it is unset or empty.
fn set(name: &str) -> Option<OsString> {
    env::var_os(name).filter(|value| !value.is_empty())
}

/// As [`set`], for text.
pub(crate) fn text(name: &str) -> Result<Option<String>> {
    set(name).map(|value| value.into_string().map_err(|_| Error::new(format!("{name} is not text")))).transpose()
}

impl Settings {
    pub(crate) fn from_env() -> Result<Self> {
        let config = match (set("GROTZ_CONFIG_DIR"), set("HOME")) {
            (Some(dir), _) => PathBuf::from(dir),
            (None, Some(home)) => PathBuf::from(home).join(".config/grotz"),
            (None, None) => return Err(Error::new("neither GROTZ_CONFIG_DIR nor HOME is set")),
        };
        let file = |variable: &str, name: &str| set(variable).map_or_else(|| config.join(name), PathBuf::from);
        let pause = match set("GROTZ_LOOK_SECONDS") {
            None => 30,
            Some(text) => {
                text.to_str().and_then(|t| t.parse().ok()).ok_or_else(|| Error::new("GROTZ_LOOK_SECONDS is not a number of seconds"))?
            }
        };
        Ok(Self {
            app: file("GROTZ_APP_FILE", "app"),
            root: file("GROTZ_ROOT_FILE", "root"),
            tenants: file("GROTZ_REVOKED_FILE", "revoked"),
            key: config.join("key"),
            pool: config.join("pool"),
            own: file("GROTZ_TENANT_DIR", "tenants"),
            fly: set("FLY").unwrap_or_else(|| "fly".into()),
            now: set("GROTZ_DEPLOY_NOW").is_some(),
            pause: Duration::from_secs(pause),
            org: text("GROTZ_FLY_ORG")?,
            max_executors: match text("GROTZ_MAX_EXECUTORS")? {
                None => None,
                Some(text) => Some(text.parse().map_err(|_| Error::new("GROTZ_MAX_EXECUTORS is not a number"))?),
            },
        })
    }

    /// Between two looks at something that takes seconds.
    pub(crate) fn short_pause(&self) -> Duration {
        self.pause.min(Duration::from_secs(5))
    }
}
