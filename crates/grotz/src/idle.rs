//! Waits until nobody builds on an app: its machine stops by itself after `IDLE_MINUTES` (fly.toml) without a call, and
//! a build that runs would lose a machine that restarts. `wait-idle.sh` has the same rules for the deploy workflow.

use std::thread;
use std::time::Duration;

use serde_json::Value;

use crate::error::{Error, Result};
use crate::fly::Fly;
use crate::secret::Secret;

/// An hour, at two looks a minute.
const LOOKS: u32 = 120;

pub(crate) fn wait(fly: &Fly, app: &Secret, pause: Duration) -> Result<()> {
    for look in 0..=LOOKS {
        if look > 0 {
            #[expect(clippy::disallowed_methods, reason = "fly has no event for a machine that stops")]
            thread::sleep(pause);
        }
        // A list that can't be read says nothing about builds: look again. An app with no machine yet is idle.
        let machines = fly.read(&["machine", "list", "--app", app.expose(), "--json"]).ok();
        match machines.as_deref().and_then(awake) {
            Some(false) => {
                eprintln!("wait-idle: no machine is running");
                return Ok(());
            }
            Some(true) if look % 10 == 0 => eprintln!("wait-idle: a machine is running; waiting until it sleeps"),
            None if look % 10 == 0 => eprintln!("wait-idle: the machines can't be listed; trying again"),
            _ => {}
        }
    }
    Err(Error::new("wait-idle: not idle within 60 minutes, so nothing was done to that app"))
}

/// The states in which a machine runs nothing and begins nothing by itself (<https://fly.io/docs/machines/machine-states>).
/// A machine that failed is one: to wait for it would hold up the deploy that repairs it. `created` is not: Fly shows it
/// for a moment in an update, and then the machine starts.
const AT_REST: [&str; 8] = ["stopped", "suspended", "archived", "failed", "launch_failed", "destroyed", "replaced", "migrated"];

/// Whether any machine in `fly machine list --json` is in any state but those. `None` if it isn't a list.
fn awake(json: &str) -> Option<bool> {
    let machines: Value = serde_json::from_str(json).ok()?;
    Some(machines.as_array()?.iter().any(|m| !m["state"].as_str().is_some_and(|state| AT_REST.contains(&state))))
}

#[cfg(test)]
mod tests {
    use super::{AT_REST, awake};

    #[test]
    fn only_a_list_of_machines_at_rest_is_idle() {
        assert_eq!(awake("[]"), Some(false));
        assert_eq!(awake(r#"[{"state":"stopped"},{"state":"suspended"}]"#), Some(false));
        for state in AT_REST {
            assert_eq!(awake(&format!(r#"[{{"state":"{state}"}}]"#)), Some(false), "{state}");
        }
        for state in ["created", "started", "starting", "stopping", "replacing", "updating", "restarting", "unheard-of"] {
            assert_eq!(awake(&format!(r#"[{{"state":"stopped"}},{{"state":"{state}"}}]"#)), Some(true), "{state}");
        }
        assert_eq!(awake(r#"[{"id":"no state"}]"#), Some(true));
        for unreadable in ["", "{}", "null", "Error: no"] {
            assert_eq!(awake(unreadable), None, "{unreadable:?}");
        }
    }
}
