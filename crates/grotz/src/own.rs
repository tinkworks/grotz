//! Tenants with an app, a volume and a key of their own, from before the shared app. None can be made any more.

use std::path::PathBuf;

use crate::apps::{Apps, Copy, Executor, Image, Link, NEW_VOLUME, cache_bytes, join_apps, new_name, parse_apps};
use crate::error::{Error, Result};
use crate::files::{self, Lock};
use crate::fly::When;
use crate::pool;
use crate::say;
use crate::secret::{Secret, app_name, random_hex};
use crate::settings::Settings;

/// A tenant's file.
#[derive(Debug, PartialEq, Eq)]
struct File {
    app: Secret,
    key: Secret,
    executors: Vec<Secret>,
    /// What was last set of the private link.
    link: String,
    /// The app that a run began to destroy, and another one of its organization. That one shows a later run that it sees
    /// the organization, so that an app that isn't listed there is gone.
    destroying: Vec<Secret>,
}

impl File {
    /// `None` if it can't be read whole. The first files had no executors, and later ones no link.
    fn parse(text: &str) -> Option<Self> {
        let (mut app, mut key, mut executors, mut link, mut destroying) = (None, None, None, None, None);
        for line in text.lines() {
            let (name, value) = line.split_once('=')?;
            let field = match name {
                "app" => &mut app,
                "key" => &mut key,
                "executors" => &mut executors,
                "link" => &mut link,
                "destroying" => &mut destroying,
                _ => return None,
            };
            if field.replace(value).is_some() {
                return None;
            }
        }
        Some(Self {
            app: app_name(app?)?,
            key: key.filter(|key| !key.is_empty()).map(Secret::new)?,
            executors: parse_apps(executors.unwrap_or_default())?,
            link: link.unwrap_or_default().to_owned(),
            destroying: parse_apps(destroying.unwrap_or_default())?,
        })
    }

    fn text(&self) -> String {
        let (app, key) = (self.app.expose(), self.key.expose());
        let mut text = format!("app={app}\nkey={key}\nexecutors={}\nlink={}\n", join_apps(&self.executors), self.link);
        if !self.destroying.is_empty() {
            text += &format!("destroying={}\n", join_apps(&self.destroying));
        }
        text
    }
}

fn check_name(tenant: &str) -> Result<()> {
    let plain = tenant.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b"_-".contains(&b));
    if plain && (1..=64).contains(&tenant.len()) && !tenant.starts_with(['-', '_']) {
        return Ok(());
    }
    Err(Error::new("tenant names are lowercase letters, digits, - and _ (at most 64), or owner/repo"))
}

struct Own<'s> {
    settings: &'s Settings,
    apps: Apps<'s>,
    dry: bool,
    tenant: &'s str,
    path: PathBuf,
    file: File,
}

impl<'s> Own<'s> {
    /// In a dry run the tenant needn't exist.
    fn open(settings: &'s Settings, dry: bool, tenant: &'s str) -> Result<Self> {
        check_name(tenant)?;
        let path = settings.own.join(tenant);
        let file = match files::read(&path)? {
            Some(text) => {
                File::parse(&text).ok_or_else(|| Error::new(format!("{} is incomplete, or not as this wrote it", path.display())))?
            }
            None if dry => {
                eprintln!("# dry run: no state for {tenant}, so the app name below is a stand-in");
                let (app, key) = (Secret::new("grotz-0123456789ab"), Secret::new(""));
                File { app, key, executors: Vec::new(), link: String::new(), destroying: Vec::new() }
            }
            None => return Err(Error::new(format!("no tenant named {tenant}"))),
        };
        pool::refuse_executors(settings, [&file.app].into_iter().chain(&file.executors))?;
        let secrets = [&file.app, &file.key].into_iter().chain(&file.executors).cloned().collect();
        Ok(Self { settings, apps: Apps::new(settings, dry, secrets), dry, tenant, path, file })
    }

    fn save(&self) -> Result<()> {
        if self.dry { Ok(()) } else { files::replace(&self.path, &self.file.text()) }
    }

    /// The app, its address and the lines for the project's user.bazelrc.
    fn report(&self) -> Result<()> {
        let (app, key) = (self.file.app.expose(), self.file.key.expose());
        say(&format!(
            "app: {app}\nurl: grpcs://{app}.fly.dev\n\
             build:fly --remote_executor=grpcs://{app}.fly.dev\n\
             build:fly --remote_header=x-grotz-key={key}\n"
        ))
    }

    fn rotate_key(&mut self) -> Result<()> {
        self.file.key = Secret::new(random_hex::<32>()?);
        self.apps.hide(&self.file.key);
        let set = || {
            // Not staged: setting the secret restarts the machine with the new key. The executors check wake requests
            // with it.
            self.apps.set_key(&self.file.app, When::Now, &self.file.key)?;
            self.file.executors.iter().try_for_each(|app| self.apps.set_key(app, When::Now, &self.file.key))?;
            self.save()
        };
        set().map_err(|e| {
            let tenant = self.tenant;
            e.and(format!("{tenant} may have a new key that was not kept; run 'grotz tenant rotate-key {tenant}' again for another"))
        })?;
        if self.dry { Ok(()) } else { self.report() }
    }

    /// Destroys one of the tenant's apps. `false` if it isn't listed and may be there all the same, out of this account's
    /// sight. It counts as gone only if an earlier run began to destroy it, and another app of its organization, which that
    /// run wrote down, is listed still.
    fn destroy_app(&mut self, app: &Secret) -> Result<bool> {
        if self.dry {
            return self.apps.destroy(app).map(|()| true);
        }
        let apps = self.apps.list()?;
        let Some(listed) = apps.iter().find(|listed| listed.name == app.expose()) else {
            let witness = self.file.destroying.get(1).filter(|_| self.file.destroying.first() == Some(app));
            return Ok(witness.is_some_and(|witness| apps.iter().any(|listed| listed.name == witness.expose())));
        };
        let beside = apps.iter().filter(|other| other.name != listed.name);
        let beside = beside.filter(|other| other.organization.is_some() && other.organization == listed.organization);
        // The tenant's own app rather than one that may go sooner.
        let witness = beside.min_by_key(|other| other.name != self.file.app.expose()).and_then(|other| app_name(&other.name));
        self.file.destroying = [app.clone()].into_iter().chain(witness).collect();
        self.save()?;
        self.apps.destroy(app)?;
        Ok(true)
    }

    fn drop_executor(&mut self) -> Result<()> {
        self.file.executors.pop();
        self.file.destroying.clear();
        self.save()
    }

    fn destroy(&mut self) -> Result<()> {
        if files::read(&self.settings.app)?.is_some_and(|app| app.trim_end_matches('\n') == self.file.app.expose()) {
            return Err(Error::new(format!("{} is the shared app, which every tenant uses; it is not destroyed from here", self.tenant)));
        }
        let tenant = self.tenant;
        while let Some(app) = self.file.executors.last().cloned() {
            if !self.destroy_app(&app)? {
                let left = self.file.executors.len() - 1;
                return Err(Error::new(format!(
                    "the last executor of {tenant} isn't among the apps this fly sees, so it can't be removed; if it is really gone, or \
                     was never made, forget it first: grotz tenant executors {tenant} {left} --yes"
                )));
            }
            self.drop_executor()?;
        }
        if !self.destroy_app(&self.file.app.clone())? {
            return Err(Error::new(format!(
                "the app of {tenant} isn't among the apps this fly sees, so it can't be removed; sign in to its account, or if it is \
                 really gone, remove {}",
                self.path.display()
            )));
        }
        if self.dry { Ok(()) } else { files::remove(&self.path) }
    }

    /// Removes the last executor. One that isn't listed is forgotten, but only with `yes`.
    fn remove_executor(&mut self, app: &Secret, yes: bool) -> Result<()> {
        if !self.destroy_app(app)? {
            self.apps.exists(app, &self.file.app)?; // it fails if this is another account
            if !yes {
                return Err(Error::new(format!(
                    "the last executor of {} isn't among the apps this fly sees, so it can't be removed; if it is really gone, or was \
                     never made, add --yes to forget it",
                    self.tenant
                )));
            }
            say(&format!(
                "grotz: forgot {}, which isn't among the apps this fly sees; if it is somewhere still, it goes on costing money until \
                 you destroy it\n",
                app.expose()
            ))?;
        }
        self.drop_executor()
    }

    /// Makes or destroys executors until there are `count`, deploys each on the image that the tenant's machine runs, and
    /// opens that machine's private link to them. If it was just deployed, a link that is as it was is left alone: to set it
    /// would restart the machine a second time, with the executors already at work.
    fn set_executors(&mut self, count: usize, yes: bool, deployed: bool, copy: &Copy) -> Result<()> {
        while self.file.executors.len() > count
            && let Some(app) = self.file.executors.last().cloned()
        {
            self.remove_executor(&app, yes)?;
        }
        let before = self.file.executors.len();
        while self.file.executors.len() < count {
            let app = new_name()?;
            self.apps.hide(&app);
            self.file.executors.push(app);
            self.save()?; // before it is made, so that it is never lost
        }
        let mut linked = Vec::new();
        if count > 0 {
            let main = &self.file.app;
            // A dry run asks nothing, as the tenant may not exist.
            let image = if self.dry { Image::stand_in() } else { self.apps.image(main)? };
            for (n, app) in self.file.executors.iter().enumerate() {
                let (volume, gigabytes) = if self.dry {
                    if n >= before {
                        self.apps.create(app)?;
                        self.apps.add_private(app)?;
                        self.apps.create_volume(app)?;
                    }
                    (NEW_VOLUME.0.to_owned(), NEW_VOLUME.1)
                } else {
                    let (volume, _) = self.apps.prepare(app, main, false)?;
                    (volume.name, volume.gigabytes)
                };
                // Each time: a run that stopped half way may not have set it.
                self.apps.set_key(app, When::NextDeploy, &self.file.key)?;
                let cache = cache_bytes(gigabytes)?;
                self.apps.deploy_executor(&Executor { app, main, image: &image, volume: &volume, cache, drop_main_data: false }, copy)?;
                linked.push((app, self.apps.address(app)?));
                if !self.dry {
                    self.apps.only_private(app)?;
                }
            }
        }
        let link = Link::to(&linked);
        let tenant = self.tenant;
        if self.dry {
            if deployed {
                say("# only if the private link changed:\n")?;
            }
            return self.apps.set_link(&self.file.app, &link);
        }
        if deployed && link.line() == self.file.link {
            return say(&format!("grotz: {tenant} has {count} executor(s), and its private link is as it was\n"));
        }
        // Forgotten first, so that a failure here is made good by the next run.
        self.file.link.clear();
        self.save()?;
        self.apps.set_link(&self.file.app, &link)?;
        self.file.link = link.line();
        self.save()?;
        say(&format!("grotz: {tenant} has {count} executor(s)\n"))
    }

    fn deploy(&mut self, copy: &Copy) -> Result<()> {
        self.apps.deploy_main(&self.file.app, copy)?;
        let (tenant, count) = (self.tenant, self.file.executors.len());
        if count == 0 {
            return Ok(());
        }
        // Without executors on the new image the tenant has none: they refuse to start on another one.
        self.set_executors(count, false, true, copy).map_err(|e| {
            e.and(format!(
                "{tenant} was deployed, but its {count} executor(s) are not on the new image; they will not start until you run: \
                 grotz tenant executors {tenant} {count}"
            ))
        })
    }
}

pub(crate) enum Change {
    RotateKey,
    Destroy { yes: bool },
    Executors { count: usize, yes: bool },
    Deploy,
}

pub(crate) fn change(settings: &Settings, dry: bool, tenant: &str, change: Change) -> Result<()> {
    check_name(tenant)?;
    let max = settings.max_executors.unwrap_or(2);
    match change {
        Change::Destroy { yes: false } => {
            return Err(Error::new(format!("destroy removes the app {tenant} and its volume for good; add --yes")));
        }
        Change::Executors { count, .. } if count > max => {
            return Err(Error::new(format!("COUNT must be 0 to {max} (GROTZ_MAX_EXECUTORS)")));
        }
        _ => {}
    }
    // The pool's lock: an app must not join the pool while this changes or destroys it.
    let _lock = if dry { None } else { Some(Lock::take(&settings.pool)?) };
    let mut own = Own::open(settings, dry, tenant)?;
    match change {
        Change::RotateKey => own.rotate_key(),
        Change::Destroy { .. } => own.destroy(),
        Change::Executors { count, yes } => own.set_executors(count, yes, false, &Copy::find()?),
        Change::Deploy => own.deploy(&Copy::find()?),
    }
}

pub(crate) fn show(settings: &Settings, tenant: &str) -> Result<()> {
    Own::open(settings, false, tenant)?.report()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn files_of_every_age_are_read() {
        let text = "app=grotz-a\nkey=k=\nexecutors=b,c\nlink=PRIVATE_PORTS=1 EXECUTORS=b\n";
        assert_eq!(File::parse(text).unwrap().text(), text);
        let text = text.to_owned() + "destroying=c,d\n";
        assert_eq!(File::parse(&text).unwrap().text(), text);
        assert_eq!(File::parse("app=grotz-a\nkey=k\n").unwrap().text(), "app=grotz-a\nkey=k\nexecutors=\nlink=\n");
    }

    #[test]
    fn a_file_that_is_not_as_it_was_written_is_refused() {
        for bad in
            ["", "app=a\n", "app=\nkey=k\n", "app=a\nkey=\n", "app=a\nkey=k\nexecutors=b,\n", "app=a\nkey=k\nexec", "app=a\napp=b\nkey=k\n"]
        {
            assert_eq!(File::parse(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn names_of_tenants() {
        for good in ["acme", "a-b_1"] {
            assert!(check_name(good).is_ok(), "{good}");
        }
        for bad in ["", "-a", "_a", "A", "a.b", "..", &"a".repeat(65)] {
            assert!(check_name(bad).is_err(), "{bad:?}");
        }
    }
}
