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
    /// The command that is `fly`.
    pub(crate) fly: OsString,
    /// Restart the machine without waiting until it sleeps.
    pub(crate) now: bool,
    /// Between two looks at whether it sleeps.
    pub(crate) pause: Duration,
}

impl Settings {
    pub(crate) fn from_env() -> Result<Self> {
        let set = |name: &str| env::var_os(name).filter(|value| !value.is_empty());
        let file = |variable: &str, name: &str| -> Result<PathBuf> {
            if let Some(path) = set(variable) {
                return Ok(path.into());
            }
            let home = set("HOME").ok_or_else(|| Error::new(format!("neither {variable} nor HOME is set")))?;
            Ok(PathBuf::from(home).join(".config/grotz").join(name))
        };
        let pause = match set("GROTZ_LOOK_SECONDS") {
            None => 30,
            Some(text) => {
                text.to_str().and_then(|t| t.parse().ok()).ok_or_else(|| Error::new("GROTZ_LOOK_SECONDS is not a number of seconds"))?
            }
        };
        Ok(Self {
            app: file("GROTZ_APP_FILE", "app")?,
            root: file("GROTZ_ROOT_FILE", "root")?,
            tenants: file("GROTZ_REVOKED_FILE", "revoked")?,
            fly: set("FLY").unwrap_or_else(|| "fly".into()),
            now: set("GROTZ_DEPLOY_NOW").is_some(),
            pause: Duration::from_secs(pause),
        })
    }
}
