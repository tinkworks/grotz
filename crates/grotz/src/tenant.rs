//! The commands for tenants: what they look at, refuse and say. What they change is in `plan`.

use std::fmt::Write as _;
use std::io::{self, Write as _};
use std::path::Path;

use grotz_keys::{Generation, Root, Tenant};
use ring::rand::{SecureRandom, SystemRandom};

use crate::error::{Error, Result};
use crate::files::{self, Lock};
use crate::fly::Fly;
use crate::live::{Live, look, take};
use crate::plan::{self, Change, Given, Refusal, Step, When};
use crate::secret::Secret;
use crate::settings::Settings;
use crate::tenants::{Entry, Tenants};

pub(crate) fn parse(name: &str) -> Result<Tenant> {
    if !name.contains('/') {
        return Err(Error::new("a tenant is owner/repo; one without a slash has its own app, and tenant.sh still runs that"));
    }
    name.parse().map_err(|e: grotz_keys::Invalid| Error::new(e.to_string()))
}

/// To stdout, where keys may go. Without a panic if nobody reads it.
fn say(text: &str) -> Result<()> {
    io::stdout().write_all(text.as_bytes()).map_err(|e| Error::new(format!("the answer can't be printed: {e}")))
}

/// The name of the shared app.
fn read_app(settings: &Settings, dry: bool) -> Result<Secret> {
    let file = settings.app.display();
    let name = match files::read(&settings.app)? {
        Some(text) => text.trim_end_matches('\n').to_owned(),
        None if dry => {
            eprintln!("# dry run: no {file}, so the app name is a stand-in");
            "grotz-0123456789ab".to_owned()
        }
        None => return Err(Error::new(format!("no app name in {file}"))),
    };
    if name.is_empty() || !name.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-') {
        return Err(Error::new(format!("{file} does not hold an app name")));
    }
    Ok(Secret::new(name))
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
    if change == Change::Remove {
        if plan.steps.is_empty() {
            return say(&format!("grotz: {tenant} is revoked already\n"));
        }
        if !known {
            eprintln!("grotz: {tenant} was not added here; revoking it all the same");
        }
    }
    if dry {
        show_steps(&plan.steps)?;
    } else {
        let mut live = Live { settings, fly, app: app.clone() };
        take(&plan.steps, &mut live).map_err(|(step, error)| match stopped(settings, change, tenant, step) {
            Some(why) => error.meaning(why),
            None => error,
        })?;
    }
    match plan.generation {
        Some(generation) => report(dry, &app, root.as_ref(), tenant, generation),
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
            "the app has a list of revoked tenants but there is no {file}; copy that file here first, from the machine where \
             tenants were last changed (without it, revoked keys would work again)"
        ),
        Refusal::OlderCopy(marker) => format!(
            "{file} is an older copy: tenants were changed since, from another machine. Copy the file here from there, over this \
             one; it is the one with the line 'marker {marker}' (with this one, revoked keys would work again). If that one is refused too, {}",
            merge(settings)
        ),
        Refusal::MarkerLost => format!(
            "the app lacks the secret that says which list it has, and {file} says that it had one. If nobody has a newer \
             copy of that file, delete its lines that begin with 'marker', and run this again"
        ),
    })
}

/// What to do after two machines changed tenants at the same time: neither file knows the other's marker.
fn merge(settings: &Settings) -> String {
    format!(
        "make one file of the two machines' {}, with each 'marker' line of both once, and for each tenant the line with the higher \
         number, or of two with the same number the revoked one. Put it on both machines, and run the command again",
        settings.tenants.display()
    )
}

/// What it means that a change stopped at this step, or `None` if the failure says it all.
fn stopped(settings: &Settings, change: Change, tenant: &Tenant, step: &Step) -> Option<String> {
    let (file, line) = (settings.tenants.display(), change.line(tenant));
    match step {
        Step::KeepRoot { .. } | Step::WriteTenants(_) => None,
        Step::CheckMarkers { when: When::After, .. } => Some(format!(
            "GROTZ_REVOKED was set, but it isn't sure that it is still this list. If fly only failed to answer, run '{line}' again. \
             If another machine changed tenants at the same time, a key that was revoked may work: {}",
            merge(settings)
        )),
        Step::RemoveMarkers(_) => {
            Some(format!("the change is live, but the marker of the list before it is still on the app; run '{line}' again to finish"))
        }
        Step::WaitUntilIdle | Step::SetSecret { .. } | Step::CheckMarkers { when: When::Before, .. } => {
            let meanwhile = match change {
                Change::Add => "If its removal never went through, the old key still works.",
                Change::RotateKey | Change::Remove => "Until then the old key still works.",
            };
            Some(format!(
                "the change is NOT live: GROTZ_REVOKED was not set. {meanwhile} It is kept in {file}; run '{line}' again to finish."
            ))
        }
    }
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
    take(&steps, &mut Live { settings, fly, app }).map_err(|(step, error)| {
        if matches!(step, Step::KeepRoot { .. }) {
            return error;
        }
        error.meaning(format!(
            "GROTZ_ROOT was not set, so no tenant's key works yet. The root is kept in {root}; run 'grotz tenant init-root' again to finish."
        ))
    })?;
    say(&format!("grotz: GROTZ_ROOT is set from {root}\n"))
}

/// Random bytes, in hex.
fn random_hex<const BYTES: usize>() -> Result<String> {
    let mut bytes = [0; BYTES];
    SystemRandom::new().fill(&mut bytes).map_err(|_| Error::new("the system gave no random bytes"))?;
    Ok(bytes.iter().fold(String::new(), |mut hex, byte| {
        let _ = write!(hex, "{byte:02x}");
        hex
    }))
}
