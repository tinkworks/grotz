//! The commands for tenants: what they look at, refuse and say. What they change is in `plan`.

use std::fmt::Write as _;
use std::path::Path;

use grotz_keys::{Generation, Root, Tenant};

use crate::error::{Error, Result};
use crate::files::{self, Lock};
use crate::fly::Fly;
use crate::live::{Live, Stopped, look, take};
use crate::plan::{self, Change, Given, Refusal, Seen, Step};
use crate::pool;
use crate::say;
use crate::secret::{Secret, app_name, random_hex};
use crate::settings::Settings;
use crate::tenants::{Entry, Tenants};

pub(crate) fn parse(name: &str) -> Result<Tenant> {
    if !name.contains('/') {
        return Err(Error::new("a tenant is owner/repo; one without a slash has an app of its own, and can't be added or removed"));
    }
    name.parse().map_err(|e: grotz_keys::Invalid| Error::new(e.to_string()))
}

/// What to do without it.
const NAME_IT: &str =
    "write the name of the Fly app that runs grotz there ('fly apps list' has it), as the README does under \"One for each tenant\"";

/// The name of the shared app.
fn read_app(settings: &Settings, dry: bool) -> Result<Secret> {
    let file = settings.app.display();
    let name = match files::read(&settings.app)? {
        Some(text) => text.trim_end_matches('\n').to_owned(),
        None if dry => {
            eprintln!("# dry run: no {file}, so the app name is a stand-in");
            "grotz-0123456789ab".to_owned()
        }
        None => {
            return Err(Error::new(format!("no app name in {file}: {NAME_IT}")));
        }
    };
    let app = app_name(&name).ok_or_else(|| Error::new(format!("{file} does not hold an app name: {NAME_IT}")))?;
    pool::refuse_executors(settings, [&app])?;
    Ok(app)
}

/// The root, or `None` if there is no file.
fn read_root(file: &Path) -> Result<Option<Secret>> {
    let Some(text) = files::read_secret(file)? else { return Ok(None) };
    let text = text.trim_end_matches('\n');
    // Not every character: `fly secrets import` drops quotes and what follows a #.
    let plain = text.bytes().all(|b| b.is_ascii_alphanumeric() || b"+/=_.-".contains(&b));
    if !plain || Root::new(text).is_err() {
        let file = file.display();
        return Err(Error::new(format!("{file} does not hold a root: at least 32 characters, only letters, digits and + / = _ . -")));
    }
    Ok(Some(Secret::new(text)))
}

/// The root that must be there, but for a dry run.
fn need_root(settings: &Settings, dry: bool) -> Result<Option<Secret>> {
    let root = read_root(&settings.root)?;
    if root.is_none() && !dry {
        let file = settings.root.display();
        return Err(Error::new(format!("no root in {file}; run 'grotz tenant init-root', or copy the one GROTZ_ROOT was set from")));
    }
    Ok(root)
}

/// The list, or `None` if there is no file.
fn read_tenants(file: &Path) -> Result<Option<Tenants>> {
    let Some(text) = files::read(file)? else { return Ok(None) };
    let broken = || Error::new(format!("{} is not as this wrote it; fix it before changing anything", file.display()));
    Tenants::parse(&text).map(Some).ok_or_else(broken)
}

/// Prints the steps.
fn show_steps(steps: &[Step]) -> Result<()> {
    steps.iter().filter_map(Step::shown).try_for_each(|line| say(&format!("{line}\n")))
}

/// The key, and the lines for the project's user.bazelrc.
fn report(dry: bool, app: &Secret, root: Option<&Secret>, tenant: &Tenant, generation: Generation) -> Result<()> {
    let key = match root {
        Some(root) if !dry => Some(Root::new(root.expose()).map_err(|e| Error::new(e.to_string()))?.key(tenant, generation)),
        _ => None,
    };
    let (address, key) = key.as_ref().map_or(("<redacted>", "<redacted>"), |key| (app.expose(), key.expose()));
    say(&format!(
        "tenant: {tenant}\nkey: {key}\n\
         build:fly --remote_executor=grpcs://{address}.fly.dev\n\
         build:fly --remote_header=x-grotz-tenant={tenant}\n\
         build:fly --remote_header=x-grotz-key={key}\n"
    ))
}

/// `add`, `rotate-key` and `remove`.
pub(crate) fn change(settings: &Settings, dry: bool, change: Change, tenant: &Tenant) -> Result<()> {
    let app = read_app(settings, dry)?;
    // To revoke a key takes no root.
    let root = if change == Change::Remove { None } else { need_root(settings, dry)? };
    let _lock = if dry { None } else { Some(Lock::take(&settings.tenants)?) };
    let fly = Fly::new(settings.fly.clone(), [Some(app.clone()), root.clone()].into_iter().flatten().collect());
    let file = read_tenants(&settings.tenants)?;
    let (mut tenants, markers) = if dry {
        // As if the app were as this file left it.
        let tenants = file.unwrap_or_default();
        let markers = tenants.on_app().clone();
        (tenants, markers)
    } else {
        let why = format!("the app's secrets could not be listed to see whether {} is the newest list", settings.tenants.display());
        let (names, markers) = look(&fly, &app).map_err(|e| e.meaning(why))?;
        let revoked_is_set = names.iter().any(|name| name == "GROTZ_REVOKED");
        let tenants = plan::newest(file, revoked_is_set, &markers).map_err(|refusal| refused(settings, tenant, &refusal))?;
        if revoked_is_set && markers.is_empty() {
            let file = settings.tenants.display();
            eprintln!(
                "grotz: the app doesn't say yet which list it has, so {file} is taken for the newest; from the next change on it does"
            );
        }
        (tenants, markers)
    };
    let known = tenants.get(tenant).is_some();
    if dry && !known && change == Change::RotateKey {
        // As if it had been added.
        tenants = tenants.with(tenant, Entry { generation: Generation::FIRST, revoked: false, unfinished: None });
    }
    let given = Given { markers: &markers, random: &random_hex::<8>()?, now: settings.now };
    let plan = plan::plan(&tenants, change, tenant, &given).map_err(|refusal| refused(settings, tenant, &refusal))?;
    if change == Change::Remove && !known {
        eprintln!("grotz: {tenant} was not added here; revoking it all the same");
    }
    for (other, unfinished) in &plan.others {
        let key = match unfinished {
            Change::Remove => "its key stops working".to_owned(),
            Change::Add | Change::RotateKey => {
                format!("any older key of it stops working, and 'grotz tenant show {other}' prints the new one")
            }
        };
        eprintln!("grotz: this also finishes '{}', which had stopped: {key}", unfinished.line(other));
    }
    if dry {
        show_steps(&plan.steps)?;
    } else {
        let mut live = Live { settings, fly, app: app.clone() };
        match take(&plan.steps, &mut live) {
            Ok(()) => {}
            // The change is live, and the file says so.
            Err(Stopped { step: Step::RemoveMarkers { .. }, error, .. }) => {
                let why = "the change is live. Only the marker of the list before it is still on the app; the next change removes it";
                eprintln!("{}", error.meaning(why));
            }
            Err(at) => return Err(stopped(settings, change, tenant, at)),
        }
    }
    match plan.generation {
        Some(generation) => {
            report(dry, &app, root.as_ref(), tenant, generation)?;
            if change == Change::Add {
                // Not among the lines for user.bazelrc, which a pipe may take.
                eprintln!(
                    "grotz: each action must name the tenant too: exec_properties = {{\"grotz-tenant\": \"{tenant}\"}} in the project's execution \
                     platform (README, \"A key for each repository\")"
                );
            }
            Ok(())
        }
        None if dry => Ok(()),
        None => say(&format!("grotz: {tenant} is revoked\n")),
    }
}

fn refused(settings: &Settings, tenant: &Tenant, refusal: &Refusal) -> Error {
    let file = settings.tenants.display();
    Error::new(match refusal {
        Refusal::NotATenant => format!("no tenant named {tenant}; add it first"),
        Refusal::IsRevoked => format!("{tenant} is revoked; '{}' gives it a new key", Change::Add.line(tenant)),
        Refusal::TooMany => format!("{tenant}, or the list, has had as many changes as can be counted"),
        Refusal::NoFile => format!(
            "the app has a list of revoked tenants but there is no {file}, or nothing in it; copy that file here first, from the machine where \
             tenants were last changed (without it, revoked keys would work again)"
        ),
        Refusal::OlderCopy(marker) => format!(
            "{file} is an older copy, or one of two that were changed at the same time: the app has the list with the line \
             'marker {marker}', which another machine set. Nothing was changed: with this file, revoked keys could work again. {}",
            merge(settings)
        ),
        Refusal::Behind(marker) => format!(
            "the app still shows {marker}, which is from before {file}. Fly's list of secrets can be a little behind: try again in \
             a minute. If it stays so, another machine changed tenants at the same time. {}",
            merge(settings)
        ),
        Refusal::MarkerLost => format!(
            "the app lacks the secret that says which list it has, and {file} says that it had one. If nobody has a newer \
             copy of that file, delete its lines that begin with 'marker', and run this again"
        ),
    })
}

/// What to do when this machine's file and another's each may have what the other lacks. A test does what it says
/// (`plan/tests.rs`, `merged`; `tests/cli/tenant.rs`).
fn merge(settings: &Settings) -> String {
    format!(
        "Keep both machines' files, and make one of them:\n\
         - each 'marker' line that is in either, once, with the word next at its end\n\
         - for each tenant that is in either, one line: its name, the higher of its two numbers, and the word revoked if it is \
         revoked in either file, or else live\n\
         Put it here as {}, and run 'grotz tenant remove OWNER/REPO --yes' for a tenant that is revoked in it, or 'grotz tenant \
         add OWNER/REPO' for one that is live. Either sets the whole list. Then copy the file to the other machine, and make \
         any change that is missing. A tenant that had a new key after its removal may be revoked again: 'add' gives it another",
        settings.tenants.display()
    )
}

/// What it means that a change stopped.
fn stopped(settings: &Settings, change: Change, tenant: &Tenant, at: Stopped<'_>) -> Error {
    let (file, line) = (settings.tenants.display(), change.line(tenant));
    let old_key = |works: &str| match change {
        Change::Add => format!("If its removal never went through, the old key {works}."),
        Change::RotateKey | Change::Remove => format!("Until then the old key {works}."),
    };
    let finish = format!("It is kept in {file}; run '{line}' again to finish.");
    let unsaid = "If another machine changed tenants at the same time, that doesn't show yet: it is said then.";
    let why = match (at.step, at.seen) {
        (Step::SetSecret { .. } | Step::CheckAfter(_), Some(Seen::Clash)) => format!(
            "another machine changed tenants at the same time, and the app has only one of the two lists, so a key that was \
             revoked may work. {}",
            merge(settings)
        ),
        (Step::SetSecret { .. }, Some(Seen::Set)) => format!(
            "GROTZ_REVOKED is set, but the change may NOT be live: fly failed after that, so the machine may not have restarted \
             with it. {} {finish}",
            old_key("may still work")
        ),
        (Step::SetSecret { .. } | Step::CheckAfter(_), None) | (Step::CheckAfter(_), Some(_)) => format!(
            "the change may NOT be live: GROTZ_REVOKED may be set or not, and the app's secrets don't show which. {} {finish} {unsaid}",
            old_key("may still work")
        ),
        // Not for sure: the list of secrets can be behind.
        (Step::SetSecret { .. }, Some(Seen::NotSet)) => format!(
            "the change is most likely NOT live: fly failed, and the app doesn't show that GROTZ_REVOKED was set, though what it \
             shows can be a little behind. {} {finish} {unsaid}",
            old_key("still works")
        ),
        (Step::WaitUntilIdle | Step::CheckBefore(_), _) => {
            format!("the change is NOT live: GROTZ_REVOKED was not set. {} {finish}", old_key("still works"))
        }
        // These say it all.
        (Step::KeepRoot { .. } | Step::WriteTenants(_) | Step::RemoveMarkers { .. }, _) => return at.error,
    };
    at.error.meaning(why)
}

pub(crate) fn show(settings: &Settings, dry: bool, tenant: &Tenant) -> Result<()> {
    let app = read_app(settings, dry)?;
    let root = need_root(settings, dry)?;
    let tenants = read_tenants(&settings.tenants)?.unwrap_or_default();
    let entry = match tenants.get(tenant) {
        Some(entry) => entry,
        None if dry => Entry { generation: Generation::FIRST, revoked: false, unfinished: None },
        None => return Err(Error::new(format!("no tenant named {tenant}"))),
    };
    if let Some(change) = entry.unfinished {
        eprintln!("grotz: the last change of {tenant} is NOT live yet; run '{}' to finish", change.line(tenant));
    }
    if entry.revoked { say(&format!("{tenant}: revoked\n")) } else { report(dry, &app, root.as_ref(), tenant, entry.generation) }
}

pub(crate) fn list(settings: &Settings) -> Result<()> {
    let mut lines = String::new();
    for (tenant, entry) in read_tenants(&settings.tenants)?.unwrap_or_default().iter() {
        let state = if entry.revoked { "revoked" } else { "live" };
        let unfinished = if entry.unfinished.is_some() { " (not live yet)" } else { "" };
        let _ = writeln!(lines, "{tenant} {state}{unfinished}");
    }
    if lines.is_empty() {
        // Not on stdout, which has one tenant a line.
        eprintln!("grotz: no tenants of the shared app yet; 'grotz tenant add OWNER/REPO' makes one");
    }
    say(&lines)
}

pub(crate) fn init_root(settings: &Settings, dry: bool) -> Result<()> {
    let app = read_app(settings, dry)?;
    let _lock = if dry { None } else { Some(Lock::take(&settings.tenants)?) };
    let (root, tenants) = (settings.root.display(), settings.tenants.display());
    let mut steps = Vec::new();
    let secret = if let Some(secret) = read_root(&settings.root)? {
        secret
    } else {
        if !dry {
            // A root that is on the app but not here was made elsewhere; a new one would end every key.
            let fly = Fly::new(settings.fly.clone(), vec![app.clone()]);
            let names = fly.secret_names(&app).map_err(|e| e.meaning("could not list the app's secrets"))?;
            if names.iter().any(|name| name == "GROTZ_ROOT") {
                return Err(Error::new(format!(
                    "the app has a GROTZ_ROOT already; copy that root to {root}, and the list of revoked tenants to {tenants} \
                     (a new root would end every tenant's key)"
                )));
            }
        }
        let secret = Secret::new(random_hex::<32>()?);
        steps.push(Step::KeepRoot { file: settings.root.clone(), root: secret.clone() });
        secret
    };
    steps.extend((!settings.now).then_some(Step::WaitUntilIdle));
    steps.push(Step::SetSecret { name: "GROTZ_ROOT", value: secret.clone(), marker: None });
    if dry {
        return show_steps(&steps);
    }
    let fly = Fly::new(settings.fly.clone(), vec![app.clone(), secret]);
    take(&steps, &mut Live { settings, fly, app }).map_err(|at| {
        let what = match at.step {
            Step::KeepRoot { .. } => return at.error,
            Step::SetSecret { .. } => "fly failed, so GROTZ_ROOT may not be set, or not be live, and then no tenant's key works yet",
            _ => "GROTZ_ROOT was not set, so no tenant's key works yet",
        };
        at.error.meaning(format!("{what}. The root is kept in {root}; run 'grotz tenant init-root' again to finish."))
    })?;
    say(&format!("grotz: GROTZ_ROOT is set from {root}\n"))
}
