//! What a command will do, as data: made from what there is, before anything is done. `--dry-run` prints it, and a
//! test can look at every plan there is. The rules are those of `docs/verification/TenantKeys.tla`.
//!
//! A change of a tenant is planned whole, because what it needs to know doesn't change while it holds the lock. The
//! blue/green deploy is to choose each next step from what Fly shows at that moment instead, so that a deploy, its
//! rerun and a rollback are one procedure: then a plan has one step, and is made again after it.

use std::path::PathBuf;

use grotz_keys::{Generation, Tenant};

use crate::secret::Secret;
use crate::tenants::{Entry, Fit, Marker, Markers, Tenants};

/// A change of one tenant.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Change {
    Add,
    RotateKey,
    Remove,
}

impl Change {
    /// As the command line and the list file have it.
    pub(crate) fn command(self) -> &'static str {
        match self {
            Self::Add => "add",
            Self::RotateKey => "rotate-key",
            Self::Remove => "remove",
        }
    }

    pub(crate) fn parse(word: &str) -> Option<Self> {
        [Self::Add, Self::RotateKey, Self::Remove].into_iter().find(|change| change.command() == word)
    }

    /// The command line that makes this change, or finishes it.
    pub(crate) fn line(self, tenant: &Tenant) -> String {
        let yes = if self == Self::Remove { " --yes" } else { "" };
        format!("grotz tenant {} {tenant}{yes}", self.command())
    }
}

/// One step of a change: everything that a command does to the files or to the app is one of these.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Step {
    /// Make the file with the root, never over one that is there.
    KeepRoot { file: PathBuf, root: Secret },
    /// Replace the list file.
    WriteTenants(Tenants),
    /// A step that restarts the machine follows, and a build that runs would lose it.
    WaitUntilIdle,
    /// Go on only if the app has these markers and no others: another command may have changed it, as the lock is
    /// for this machine only.
    CheckBefore(Markers),
    /// Set a secret of the app, and a marker in the same call, which restarts its machine.
    SetSecret { name: &'static str, value: Secret, marker: Option<NewMarker> },
    /// Go on only if the app shows that this was set, and nothing from another machine.
    CheckAfter(NewMarker),
    /// Remove the markers of older lists. No machine needs to know.
    RemoveMarkers(Markers),
}

/// A marker to set, on an app that has those `beside` it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct NewMarker {
    pub(crate) marker: Marker,
    pub(crate) beside: Markers,
}

/// What the app's markers say about a `SetSecret`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Seen {
    Set,
    NotSet,
    /// Another machine set its list at the same time. Which of the two the app has can't be told.
    Clash,
}

impl NewMarker {
    pub(crate) fn seen(&self, now: &Markers) -> Seen {
        if now.iter().any(|marker| *marker != self.marker && !self.beside.contains(marker)) {
            Seen::Clash
        } else if now.contains(&self.marker) {
            Seen::Set
        } else {
            Seen::NotSet
        }
    }

    fn with_beside(&self) -> Markers {
        self.beside.iter().chain([&self.marker]).cloned().collect()
    }
}

impl Step {
    /// What `--dry-run` prints: the command a person would type. The list file has none.
    pub(crate) fn shown(&self) -> Option<String> {
        match self {
            Self::KeepRoot { file, .. } => Some(format!("openssl rand -hex 32 > {}", quoted(&file.display().to_string()))),
            Self::WriteTenants(_) => None,
            Self::WaitUntilIdle => Some("wait-idle.sh '<redacted>'".to_owned()),
            Self::CheckBefore(expected) => Some(shown_check(expected)),
            Self::CheckAfter(new) => Some(shown_check(&new.with_beside())),
            Self::SetSecret { name, marker, .. } => {
                let marker = marker.as_ref().map_or(String::new(), |marker| format!("{}=1\\n", marker.marker.pattern()));
                Some(format!("printf '{name}=%s\\n{marker}' '<redacted>' | fly secrets import --app '<redacted>'"))
            }
            Self::RemoveMarkers(markers) => {
                let names: Vec<String> = markers.iter().map(Marker::pattern).collect();
                Some(format!("fly secrets unset --stage --app '<redacted>' {}", names.join(" ")))
            }
        }
    }
}

fn shown_check(expected: &Markers) -> String {
    let names: Vec<String> = expected.iter().map(Marker::pattern).collect();
    let names = if names.is_empty() { "none".to_owned() } else { names.join(" ") };
    format!("fly secrets list --json --app '<redacted>' # GROTZ_LIST_...: {names}, or stop")
}

/// As one word for a shell.
fn quoted(text: &str) -> String {
    let plain = |c: char| c.is_ascii_alphanumeric() || "/._-+:@%=".contains(c);
    if !text.is_empty() && text.chars().all(plain) { text.to_owned() } else { format!("'{}'", text.replace('\'', r"'\''")) }
}

/// A change, and what is so once its steps are taken.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Plan {
    pub(crate) steps: Vec<Step>,
    /// The generation whose key works then, or `None` if none does.
    pub(crate) generation: Option<Generation>,
}

/// Why a change isn't made.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Refusal {
    NotATenant,
    IsRevoked,
    /// The proxy can't read a higher one, or no marker has a higher number.
    TooMany,
    /// The app has a list, but there is no file here: one made anew would leave out who was revoked.
    NoFile,
    /// The app has this marker, and the file doesn't know it: tenants were changed with another copy of the file.
    OlderCopy(Marker),
    /// The app shows this marker from before the file.
    Behind(Marker),
    /// The app lacks the marker that it had when this file was last used.
    MarkerLost,
}

/// The list to change: the file's, if nothing newer is on the app.
pub(crate) fn newest(file: Option<Tenants>, revoked_is_set: bool, markers: &Markers) -> Result<Tenants, Refusal> {
    let Some(tenants) = file else {
        return if revoked_is_set || !markers.is_empty() { Err(Refusal::NoFile) } else { Ok(Tenants::default()) };
    };
    match tenants.fits(markers) {
        Fit::Newest => Ok(tenants),
        Fit::Older(marker) => Err(Refusal::OlderCopy(marker)),
        Fit::Behind(marker) => Err(Refusal::Behind(marker)),
        Fit::Lost => Err(Refusal::MarkerLost),
    }
}

/// What a plan is made from, beside the list.
pub(crate) struct Given<'a> {
    /// The markers on the app.
    pub(crate) markers: &'a Markers,
    /// The random part of a new marker.
    pub(crate) random: &'a str,
    /// Don't wait until nobody builds.
    pub(crate) now: bool,
}

/// The steps of `change`.
///
/// A generation that was given up is never used again, whatever failed in between: that is what keeps a revoked key
/// from working. So the list file has each change before the app does, and a change that is not finished is finished
/// with the same generation. The marker is a new one each time, and the file knows it before the app has it.
///
/// What is so in the file already is still set on the app if the app may have another list.
pub(crate) fn plan(tenants: &Tenants, change: Change, tenant: &Tenant, given: &Given<'_>) -> Result<Plan, Refusal> {
    let entry = tenants.get(tenant);
    let next = |entry: Entry| entry.generation.next().ok_or(Refusal::TooMany);
    let live = |generation| Entry { generation, revoked: false, unfinished: Some(change) };
    let new = match (change, entry) {
        // The first generation needs nothing on the app.
        (Change::Add, None) => {
            let first = Entry { generation: Generation::FIRST, revoked: false, unfinished: None };
            let steps = vec![Step::WriteTenants(tenants.with(tenant, first))];
            return Ok(Plan { steps, generation: Some(first.generation) });
        }
        (Change::Add, Some(entry)) if entry.revoked => live(next(entry)?),
        (Change::Add, Some(entry)) if entry.unfinished.is_none() && !tenants.is_unfinished() => {
            return Ok(Plan { steps: Vec::new(), generation: Some(entry.generation) });
        }
        // Finished, as what it was.
        (Change::Add, Some(entry)) => entry,
        (Change::RotateKey, None) => return Err(Refusal::NotATenant),
        (Change::RotateKey, Some(entry)) if entry.revoked => return Err(Refusal::IsRevoked),
        (Change::RotateKey, Some(entry)) if entry.unfinished == Some(change) => entry,
        (Change::RotateKey, Some(entry)) => live(next(entry)?),
        (Change::Remove, Some(Entry { revoked: true, unfinished: None, .. })) if !tenants.is_unfinished() => {
            return Ok(Plan { steps: Vec::new(), generation: None });
        }
        (Change::Remove, entry) => {
            let generation = entry.map_or(Generation::FIRST, |entry| entry.generation);
            Entry { generation, revoked: true, unfinished: Some(change) }
        }
    };
    let marker = Marker::after(given.markers, given.random).ok_or(Refusal::TooMany)?;
    let after = tenants.with(tenant, new).setting(given.markers, &marker);
    let revoked = after.revoked();
    let new = NewMarker { marker: marker.clone(), beside: given.markers.clone() };

    let mut steps = vec![Step::WriteTenants(after.clone())];
    steps.extend((!given.now).then_some(Step::WaitUntilIdle));
    steps.push(Step::CheckBefore(given.markers.clone()));
    steps.push(Step::SetSecret { name: "GROTZ_REVOKED", value: Secret::new(revoked.to_string()), marker: Some(new.clone()) });
    steps.push(Step::CheckAfter(new.clone()));
    if !given.markers.is_empty() {
        // The change is live from here on, whatever becomes of the old markers.
        steps.push(Step::WriteTenants(after.finished(new.with_beside())));
        steps.push(Step::RemoveMarkers(given.markers.clone()));
    }
    steps.push(Step::WriteTenants(after.finished(Markers::from([marker]))));
    Ok(Plan { steps, generation: revoked.generation(tenant) })
}

#[cfg(test)]
mod tests;
