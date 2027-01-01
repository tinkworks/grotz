//! The one pool of executor machines beside the main app, for all tenants (README, "A second machine").
//!
//! Each executor is its own app, since Fly mounts a volume only in its app. An app's name is a secret: only `status`, a dry
//! run, and what is said of an app that is removed, forgotten or adopted name one, on this terminal.

use std::fmt;

use ring::digest::{SHA256, digest};

use crate::answers::{Machine, Volume};
use crate::apps::{Apps, Copy, Executor, Image, Link, NEW_VOLUME, cache_bytes, join_apps, new_name, parse_apps};
use crate::error::{Error, Result};
use crate::files::{self, Lock};
use crate::fly::When;
use crate::plan::quoted;
use crate::say;
use crate::secret::{Secret, app_name, hex};
use crate::settings::{self, Settings};

const AGAIN: &str = "not finished; run the same command again";

/// The pool's file.
#[derive(Debug, Default, PartialEq, Eq)]
struct File {
    /// In the order in which they wake.
    executors: Vec<Secret>,
    /// Those that `adopt-main` took.
    main_before: Vec<Secret>,
    /// What was last set on the main app.
    link: String,
    /// Which key of the main app was sent, as a part of its hash, and to whom.
    keyed: (String, Vec<Secret>),
}

impl File {
    /// `None` unless every line is as this writes it: an executor in a line that got lost would go on costing money.
    fn parse(text: &str) -> Option<Self> {
        let mut lines = text.lines();
        let mut next = |name: &str| lines.next()?.strip_prefix(name)?.strip_prefix('=');
        let executors = parse_apps(next("executors")?)?;
        let main_before = parse_apps(next("main_before")?)?;
        let link = next("link")?.to_owned();
        let (id, apps) = next("keyed")?.split_once(':')?;
        let keyed = (id.to_owned(), parse_apps(apps)?);
        lines.next().is_none().then_some(Self { executors, main_before, link, keyed })
    }

    /// `None` if there is no file.
    fn read(settings: &Settings) -> Result<Option<Self>> {
        let file = settings.pool.display();
        let Some(text) = files::read(&settings.pool)? else { return Ok(None) };
        Self::parse(&text).map(Some).ok_or_else(|| Error::new(format!("{file} is not as this wrote it; fix it before changing anything")))
    }
}

impl fmt::Display for File {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let (id, keyed) = &self.keyed;
        writeln!(f, "executors={}\nmain_before={}", join_apps(&self.executors), join_apps(&self.main_before))?;
        writeln!(f, "link={}\nkeyed={id}:{}", self.link, join_apps(keyed))
    }
}

/// Refuses if any of `apps` is an executor of the pool: a tenant's command would take its key or its volume from it.
pub(crate) fn refuse_executors<'a>(settings: &Settings, apps: impl IntoIterator<Item = &'a Secret>) -> Result<()> {
    let executors = File::read(settings)?.unwrap_or_default().executors;
    if apps.into_iter().any(|app| executors.contains(app)) {
        let file = settings.pool.display();
        return Err(Error::new(format!("that app is an executor of the pool now (executors= in {file}); 'grotz pool' is for those")));
    }
    Ok(())
}

struct Pool<'s> {
    settings: &'s Settings,
    apps: Apps<'s>,
    dry: bool,
    main: Secret,
    /// The executors take wake requests with this only. The deploy workflow doesn't have it.
    key: Option<Secret>,
    file: File,
    max: usize,
}

impl<'s> Pool<'s> {
    fn open(settings: &'s Settings, dry: bool) -> Result<Self> {
        let missing = || {
            let (app, key) = (settings.app.display(), settings.key.display());
            Error::new(format!("the main app's name and key must be in {app} and {key}"))
        };
        let read = |file| Ok(files::read(file)?.map(|text| text.trim_end_matches('\n').to_owned()).filter(|text| !text.is_empty()));
        let main = read(&settings.app)?.ok_or_else(missing)?;
        let main = app_name(&main).ok_or_else(|| Error::new(format!("{} does not hold an app name", settings.app.display())))?;
        let key = Secret::new(read(&settings.key)?.ok_or_else(missing)?);
        let mut file = File::read(settings)?.unwrap_or_default();
        if file.executors.contains(&main) {
            return Err(Error::new(format!(
                "{} has the main app among the executors; fix it before changing anything",
                settings.pool.display()
            )));
        }
        let mut key_id = hex(digest(&SHA256, key.expose().as_bytes()).as_ref());
        key_id.truncate(16);
        if file.keyed.0 != key_id {
            file.keyed = (key_id, Vec::new());
        }
        let secrets = [&main, &key].into_iter().chain(&file.executors).cloned().collect();
        let apps = Apps::new(settings, dry, secrets);
        Ok(Self { settings, apps, dry, main, key: Some(key), file, max: settings.max_executors.unwrap_or(4) })
    }

    fn save(&self) -> Result<()> {
        if self.dry { Ok(()) } else { files::replace(&self.settings.pool, &self.file.to_string()) }
    }

    fn was_main(&self, app: &Secret) -> bool {
        self.file.main_before.contains(app)
    }

    /// Makes what an executor needs before it is deployed, and reads its volume and machine.
    fn prepare(&self, app: &Secret) -> Result<(Volume, Option<Machine>)> {
        let new_volume = || Volume { name: NEW_VOLUME.0.to_owned(), gigabytes: NEW_VOLUME.1 };
        if !self.apps.exists(app, &self.main)? {
            if self.was_main(app) {
                let file = self.settings.pool.display();
                return Err(Error::new(format!("an adopted app is gone from Fly; take it out of {file}")));
            }
            self.apps.create(app)?;
            if self.dry {
                self.apps.add_private(app)?;
                self.apps.create_volume(app)?;
                return Ok((new_volume(), None));
            }
        }
        // Before the deploy, which would give an app without an address a public one.
        self.apps.only_private(app)?;
        let volume = match self.apps.volume(app)? {
            Some(volume) => volume,
            None if self.was_main(app) => return Err(Error::new("an adopted app has no volume")),
            None => {
                self.apps.create_volume(app)?;
                new_volume()
            }
        };
        if self.was_main(app) {
            // The database, the private link and the executors it had as a main machine.
            self.apps.only_key(app)?;
        }
        Ok((volume, self.apps.machine(app)?))
    }

    /// Deploys an executor on the main machine's image, if it isn't on it already. Returns its private address.
    fn deploy_executor(&self, app: &Secret, volume: &Volume, before: Option<&Machine>, image: &Image, copy: &Copy) -> Result<String> {
        let executor = Executor {
            app,
            main: &self.main,
            image,
            volume: &volume.name,
            cache: cache_bytes(volume.gigabytes)?,
            drop_main_data: self.was_main(app) || before.is_some_and(|machine| machine.env("DROP_MAIN_DATA") == "yes"),
        };
        let has_key = self.key.is_none() || self.file.keyed.1.contains(app);
        if let Some(machine) = before.filter(|machine| has_key && executor.is(machine)) {
            return Ok(machine.private_ip.clone());
        }
        if let Some(key) = &self.key {
            self.apps.set_key(app, When::NextDeploy, key)?;
        }
        if self.dry {
            let drop = if executor.drop_main_data { "; its first start deletes what it kept as a main machine" } else { "" };
            say(&format!("# volume {}, {} GB: a cache of {} GB{drop}\n", volume.name, volume.gigabytes, executor.cache >> 30))?;
        }
        if before.is_some() {
            self.apps.wait_idle(app)?; // it may be running actions
        }
        self.apps.deploy_executor(&executor, copy)?;
        match before {
            Some(machine) if self.dry && !machine.private_ip.is_empty() => Ok(machine.private_ip.clone()),
            _ => self.apps.address(app),
        }
    }

    /// Brings every executor of the pool to what it should be, then the main app's private link.
    fn apply(&mut self, copy: &Copy) -> Result<()> {
        let executors = self.file.executors.clone();
        let mut linked = Vec::new();
        if !executors.is_empty() {
            let image = self.apps.image(&self.main)?;
            for app in &executors {
                let (volume, machine) = self.prepare(app)?;
                let address = self.deploy_executor(app, &volume, machine.as_ref(), &image, copy)?;
                if !self.file.keyed.1.contains(app) {
                    self.file.keyed.1.push(app.clone());
                    self.save()?;
                }
                if !self.dry {
                    self.apps.only_private(app)?;
                }
                linked.push((app, address));
            }
        }
        let link = Link::to(&linked);
        if link.line() == self.file.link {
            eprintln!("grotz: the main app's private link is as it was");
        } else {
            // This restarts the main machine.
            self.apps.wait_idle(&self.main)?;
            // Forgotten first, so that a failure here is made good by the next run.
            self.file.link.clear();
            self.save()?;
            self.apps.set_link(&self.main, &link)?;
            self.file.link = link.line();
            self.save()?;
        }
        let (would, nothing) = if self.dry { ("would have ", "; nothing was changed") } else { ("", "") };
        eprintln!("grotz: {would}{} executor(s){nothing}", executors.len());
        Ok(())
    }

    fn remind(&self) {
        if self.dry {
            return;
        }
        eprintln!("grotz: if deploy.yml deploys the pool, tell it who is in it now:");
        if self.file.executors.is_empty() {
            eprintln!("  gh secret delete FLY_EXECUTORS");
        } else {
            let file = quoted(&self.settings.pool.display().to_string());
            eprintln!("  sed -n 's/^executors=//p' {file} | tr -d '\\n' | gh secret set FLY_EXECUTORS");
        }
    }

    /// Makes or removes executors until there are `want`. The last ones go first.
    fn count(&mut self, want: usize, yes: bool, copy: &Copy) -> Result<()> {
        if want > self.max {
            return Err(Error::new(format!("N must be 0 to {} (GROTZ_MAX_EXECUTORS)", self.max)));
        }
        // All are looked at before any is removed.
        for app in self.file.executors.iter().skip(want).rev() {
            let name = app.expose();
            if !self.apps.exists(app, &self.main)? {
                if yes {
                    continue;
                }
                return Err(Error::new(format!(
                    "{name} isn't among the apps this fly sees, so it can't be removed; if it is really gone, add --yes to forget it"
                )));
            }
            let volume = self.apps.volume(app)?.map_or_else(String::new, |v| format!(" with its volume of {} GB", v.gigabytes));
            if !yes {
                return Err(Error::new(format!("this would destroy {name}{volume} for good; add --yes")));
            }
        }
        self.reach(want, copy).map_err(|e| e.and(AGAIN))?;
        self.remind();
        Ok(())
    }

    fn reach(&mut self, want: usize, copy: &Copy) -> Result<()> {
        while self.file.executors.len() > want
            && let Some(app) = self.file.executors.last().cloned()
        {
            if self.apps.exists(&app, &self.main)? {
                self.apps.wait_idle(&app)?; // it may be running actions
                self.apps.destroy(&app)?;
            } else {
                let forgot = if self.dry { "would forget" } else { "forgot" };
                eprintln!(
                    "grotz: {forgot} {}, which isn't among the apps this fly sees, so it was not destroyed; if it is somewhere \
                     still, it goes on costing money until you destroy it",
                    app.expose()
                );
            }
            self.file.executors.pop();
            self.file.main_before.retain(|other| *other != app);
            self.file.keyed.1.retain(|other| *other != app);
            self.save()?;
        }
        while self.file.executors.len() < want {
            let app = new_name()?;
            self.apps.hide(&app);
            self.file.executors.push(app);
            self.save()?; // before it is made, so that it is never lost
        }
        self.apply(copy)
    }

    fn deploy(&mut self, copy: &Copy) -> Result<()> {
        self.apps.deploy_main(&self.main, copy)?;
        let count = self.file.executors.len();
        if count == 0 {
            return Ok(());
        }
        // An executor on the old image stops when the new main machine wakes it (proxy/scale.go).
        self.apply(copy).map_err(|e| {
            e.and(format!(
                "the main app was deployed, but not every executor is on its image; those don't run until you finish with: \
                 grotz pool count {count}"
            ))
        })
    }

    /// What both kinds of adoption need.
    fn check_adoption(&mut self, app: &Secret) -> Result<(Volume, Option<Machine>)> {
        self.apps.hide(app);
        if *app == self.main {
            return Err(Error::new("that is the main app"));
        }
        if !self.file.executors.contains(app) && self.file.executors.len() >= self.max {
            return Err(Error::new(format!("the pool has {} executors already (GROTZ_MAX_EXECUTORS)", self.max)));
        }
        if !self.apps.exists(app, &self.main)? {
            return Err(Error::new("there is no such app"));
        }
        let no_volume = || Error::new("that app has no volume, so there is nothing to keep: destroy it, and use count");
        let volume = self.apps.volume(app)?.ok_or_else(no_volume)?;
        cache_bytes(volume.gigabytes)?;
        Ok((volume, self.apps.machine(app)?))
    }

    fn adopt_executor(&mut self, app: &Secret, copy: &Copy) -> Result<()> {
        let (_, machine) = self.check_adoption(app)?;
        if machine.is_some_and(|machine| machine.env("ROLE") != "executor") {
            return Err(Error::new("that app is not an executor; adopt-main turns a main machine into one"));
        }
        self.join(app, false, copy)
    }

    fn adopt_main(&mut self, app: &Secret, yes: bool, copy: &Copy) -> Result<()> {
        let (volume, machine) = self.check_adoption(app)?;
        if !self.was_main(app) {
            let machine = machine.ok_or_else(|| Error::new("that app has no machine, so what it was can't be told"))?;
            if machine.env("ROLE") == "executor" {
                return Err(Error::new("that app is an executor already; use adopt-executor"));
            }
            // fly.toml sets it on every grotz. Any other app would lose its addresses, its secrets and its data.
            if machine.env("IDLE_MINUTES").is_empty() {
                return Err(Error::new("that app isn't a grotz (it has no IDLE_MINUTES); it is left alone"));
            }
        }
        if !yes {
            return Err(Error::new(format!(
                "{} would stop being a grotz of its own: its public addresses go, and the cache and results on its volume of {} GB \
                 are deleted (the volume stays); add --yes",
                app.expose(),
                volume.gigabytes
            )));
        }
        self.join(app, true, copy)
    }

    fn join(&mut self, app: &Secret, was_main: bool, copy: &Copy) -> Result<()> {
        let mut join = || {
            self.apps.wait_idle(app)?;
            if !self.file.executors.contains(app) {
                self.file.executors.push(app.clone());
            }
            if was_main && !self.was_main(app) {
                self.file.main_before.push(app.clone());
            }
            self.save()?;
            self.apply(copy)
        };
        join().map_err(|e| e.and(AGAIN))?;
        self.remind();
        Ok(())
    }

    fn status(&self) -> Result<()> {
        let main = self.apps.machine(&self.main)?.unwrap_or_default();
        say(&format!("main: {}\n", main.state))?;
        let count = self.file.executors.len();
        for (app, n) in self.file.executors.iter().zip(1..) {
            let name = app.expose();
            if !self.apps.exists(app, &self.main)? {
                say(&format!("{n} {name}: not on Fly (finish with: grotz pool count {count})\n"))?;
                continue;
            }
            let machine = self.apps.machine(app)?.unwrap_or_default();
            let (volume, size) = self.apps.volume(app)?.map_or(("none".to_owned(), 0), |v| (v.name, v.gigabytes));
            let public = self.apps.addresses(app)?.iter().filter(|address| !address.private).count();
            let same = !main.image.is_empty() && machine.image_name() == main.image_name();
            let on = if same { "main's image" } else { "another image than main's" };
            say(&format!("{n} {name}: {}, {on}, volume {volume} {size} GB, {public} public address(es)\n", machine.state))?;
        }
        let link = if self.file.link.is_empty() { "not set" } else { "set" };
        say(&format!("executors: {count} of at most {}; private link {link}\n", self.max))
    }
}

pub(crate) fn status(settings: &Settings) -> Result<()> {
    Pool::open(settings, false)?.status()
}

/// A command that changes the pool.
pub(crate) enum Change<'a> {
    Count { want: usize, yes: bool },
    Deploy,
    AdoptExecutor(&'a str),
    AdoptMain { app: &'a str, yes: bool },
}

pub(crate) fn change(settings: &Settings, dry: bool, change: Change<'_>) -> Result<()> {
    let app = |name| app_name(name).ok_or_else(|| Error::new("APP must be the name of a Fly app"));
    let copy = Copy::find()?;
    let _lock = if dry { None } else { Some(Lock::take(&settings.pool)?) };
    let mut pool = Pool::open(settings, dry)?;
    match change {
        Change::Count { want, yes } => pool.count(want, yes, &copy),
        Change::Deploy => pool.deploy(&copy),
        Change::AdoptExecutor(name) => pool.adopt_executor(&app(name)?, &copy),
        Change::AdoptMain { app: name, yes } => pool.adopt_main(&app(name)?, yes, &copy),
    }
}

/// The last half of `deploy`, for the deploy workflow: for the apps in `FLY_APP` and `FLY_EXECUTORS`, without the files. It
/// can't open the main app's private link, so it fails if that would be needed. Its log is public: it names no app.
pub(crate) fn deploy_executors(settings: &Settings) -> Result<()> {
    let variable = |name| settings::text(name)?.ok_or_else(|| Error::new(format!("{name} must be set")));
    let main = app_name(variable("FLY_APP")?.trim()).ok_or_else(|| Error::new("FLY_APP is not the name of an app"))?;
    let list: String = variable("FLY_EXECUTORS")?.split_whitespace().collect();
    let executors = parse_apps(&list).filter(|apps| !apps.is_empty() && !apps.contains(&main));
    let executors = executors.ok_or_else(|| Error::new("FLY_EXECUTORS is not a list of executors' apps with commas between them"))?;
    let copy = Copy::find()?;
    let apps = Apps::new(settings, false, [&main].into_iter().chain(&executors).cloned().collect());
    let pool = Pool { settings, apps, dry: false, main, key: None, file: File::default(), max: executors.len() };
    let image = pool.apps.image(&pool.main)?;
    for app in &executors {
        let volume = pool.apps.volume(app)?.ok_or_else(|| Error::new("an executor has no volume"))?;
        let machine = pool.apps.machine(app)?.filter(|machine| machine.env("ROLE") == "executor");
        let machine = machine.ok_or_else(|| Error::new("FLY_EXECUTORS names an app that is not an executor"))?;
        let address = pool.deploy_executor(app, &volume, Some(&machine), &image, &copy)?;
        if address != machine.private_ip {
            return Err(Error::new(
                "an executor has a new private address, which the main app doesn't let in; run 'grotz pool deploy' by hand",
            ));
        }
    }
    eprintln!("grotz: {} executor(s) are on the main app's image", executors.len());
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    const TEXT: &str = "executors=a,b\nmain_before=b\nlink=PRIVATE_PORTS=1 PRIVATE_ALLOW=x,y EXECUTORS=a.flycast\nkeyed=0123:a\n";

    #[test]
    fn a_file_of_the_script_is_read_and_written_the_same() {
        assert_eq!(File::parse(TEXT).unwrap().to_string(), TEXT);
        let empty = "executors=\nmain_before=\nlink=\nkeyed=0123:\n";
        assert_eq!(File::parse(empty).unwrap().to_string(), empty);
    }

    #[test]
    fn a_file_that_is_not_as_it_was_written_is_not_an_empty_one() {
        let cut: Vec<&str> = TEXT.lines().collect();
        for lines in 0..4 {
            assert_eq!(File::parse(&cut[..lines].join("\n")), None, "{lines} lines");
        }
        for (good, bad) in [("executors=a,b", "executors=a,,b"), ("executors=a,b", "executors=a b"), ("link", "lin"), ("0123:", "0123")] {
            assert_eq!(File::parse(&TEXT.replace(good, bad)), None, "{bad}");
        }
        assert_eq!(File::parse(&format!("{TEXT}more\n")), None);
    }

    #[test]
    fn debug_output_names_no_app() {
        let file = File { executors: vec![Secret::new("sekrit")], ..File::default() };
        assert!(!format!("{file:?}").contains("sekrit"));
    }
}
