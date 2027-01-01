//! Runs `fly`. What it prints is held back, and shown only if it fails, without any secret that is known here. A
//! secret's value is never an argument, where `ps` shows it to every user: it goes through stdin.
//!
//! It can't keep commands on other machines out. `fly machine lease` only shows and clears leases (flyctl 0.5.46,
//! `internal/command/machine/leases.go`), and `fly secrets import` takes its own on every machine, so one held here
//! would be in its way. A lease needs the Machines API for both the lease and the change.

use std::ffi::OsString;
use std::io::Write;
use std::process::{Command, Output, Stdio};
use std::thread;

use serde_json::Value;

use crate::error::{Error, Result};
use crate::files::uninterrupted;
use crate::secret::{Secret, blot};

pub(crate) struct Fly {
    program: OsString,
    /// Blotted out of whatever is shown.
    secrets: Vec<Secret>,
}

impl Fly {
    pub(crate) fn new(program: OsString, secrets: Vec<Secret>) -> Self {
        Self { program, secrets }
    }

    /// What `fly ARGS...` prints, for reading.
    pub(crate) fn read(&self, args: &[&str]) -> Result<String> {
        let done = uninterrupted(|| Command::new(&self.program).args(args).stdin(Stdio::null()).output());
        let output = done.map_err(|e| self.not_run(&e))?;
        self.check(&output, [])?;
        Ok(String::from_utf8_lossy(&output.stdout).into_owned())
    }

    /// The names of `app`'s secrets. An error if they can't be read whole.
    pub(crate) fn secret_names(&self, app: &Secret) -> Result<Vec<String>> {
        let json = self.read(&["secrets", "list", "--app", app.expose(), "--json"])?;
        names(&json).ok_or_else(|| Error::new("fly's list of the app's secrets can't be read"))
    }

    /// Removes secrets of `app`, without restarting its machine.
    pub(crate) fn unset_secrets(&self, app: &Secret, names: &[String]) -> Result<()> {
        let mut args = vec!["secrets", "unset", "--stage", "--app", app.expose()];
        args.extend(names.iter().map(String::as_str));
        self.read(&args).map(drop)
    }

    /// Sets secrets of `app` in one call, which restarts its machine.
    pub(crate) fn set_secrets(&self, app: &Secret, secrets: &[(&str, &Secret)]) -> Result<()> {
        let mut lines = String::new();
        for (name, value) in secrets {
            if value.expose().contains('\n') {
                return Err(Error::new(format!("the value of {name} has more than one line")));
            }
            lines.extend([name, "=", value.expose(), "\n"]);
        }
        let done = uninterrupted(|| {
            let mut child = Command::new(&self.program)
                .args(["secrets", "import", "--app", app.expose()])
                .stdin(Stdio::piped())
                .stdout(Stdio::piped())
                .stderr(Stdio::piped())
                .spawn()?;
            let stdin = child.stdin.take();
            // On a thread of its own, so that neither side waits for the other with a full pipe.
            let writer = thread::spawn(move || stdin.map_or(Ok(()), |mut stdin| stdin.write_all(lines.as_bytes())));
            let output = child.wait_with_output()?;
            let written = writer.join().unwrap_or_else(|_| Err(std::io::Error::other("the writer stopped")));
            Ok((output, written))
        });
        let (output, written) = done.map_err(|e: std::io::Error| self.not_run(&e))?;
        self.check(&output, secrets.iter().map(|(_, value)| *value))?;
        // If it didn't read all of it, it can't have set it.
        written.map_err(|e| Error::new(format!("fly did not read the secrets: {e}")))
    }

    fn check<'s>(&'s self, output: &Output, sent: impl IntoIterator<Item = &'s Secret>) -> Result<()> {
        if output.status.success() {
            return Ok(());
        }
        let said = [&output.stdout, &output.stderr].map(|bytes| String::from_utf8_lossy(bytes).trim_end_matches('\n').to_owned());
        let said = said.into_iter().filter(|text| !text.is_empty()).collect::<Vec<_>>().join("\n");
        Err(Error::saying(blot(&said, self.secrets.iter().chain(sent)), format!("fly failed ({})", output.status)))
    }

    fn not_run(&self, error: &std::io::Error) -> Error {
        Error::new(format!("{} can't be run: {error}", self.program.display()))
    }
}

/// The names in `fly secrets list --json`, or `None` if it isn't a list of secrets with names.
fn names(json: &str) -> Option<Vec<String>> {
    let secrets: Value = serde_json::from_str(json).ok()?;
    secrets.as_array()?.iter().map(|secret| secret["name"].as_str().map(str::to_owned)).collect()
}

#[cfg(test)]
mod tests {
    use super::names;

    #[test]
    fn names_are_read_whole_or_not_at_all() {
        assert_eq!(names("[]"), Some(vec![]));
        assert_eq!(names(r#"[{"name":"A","digest":"x"},{"name":"B"}]"#), Some(vec!["A".to_owned(), "B".to_owned()]));
        for bad in ["", "null", "{}", "No secrets", r#"[{"name":"A"},{"digest":"x"}]"#] {
            assert_eq!(names(bad), None, "{bad:?}");
        }
    }
}
