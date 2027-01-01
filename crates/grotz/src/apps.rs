//! What is read of an app on Fly and done to it, for the pool (`pool`) and for the tenants with an app of their own (`own`).
//!
//! A change here can't be planned whole, as the plan of a tenant's key is: an executor's address, for example, is known
//! only once it is deployed. So each step is chosen from what Fly shows at that moment, does only what isn't done yet, and
//! is done again by the same command after a failure. In a dry run what changes something is printed instead.

use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::{env, fs, thread};

use ring::digest::{SHA256, digest};

use crate::answers::{self, Address, Listed, Machine, Volume, without_digest};
use crate::error::{Error, Result};
use crate::files::{Scratch, uninterrupted};
use crate::fly::{Fly, When};
use crate::idle;
use crate::plan::quoted;
use crate::say;
use crate::secret::{Secret, app_name, hex, random_hex};
use crate::settings::Settings;

const GIB: u64 = 1 << 30;
/// As `start-executor.sh`'s default, for the actions' working files.
const EXEC_SPACE: u64 = 4 * GIB;
/// What a new executor gets, and its name.
pub(crate) const NEW_VOLUME: (&str, u64) = ("executor_data", 40);
/// What the executors reach of the main machine: the server, the worker's CAS and Valkey.
const PORTS: &str = "8980,8981,6379";
const LEFT: &str = "REPLACED_BY_THE_DEPLOY_SCRIPT";

/// The copy of this repository that the command is run in: what `deploy` deploys.
pub(crate) struct Copy {
    dir: PathBuf,
    /// `fly-executor.toml.in`.
    executor: String,
}

impl Copy {
    /// The directory the command is run in, or the nearest one above it that is a copy.
    pub(crate) fn find() -> Result<Self> {
        let here = env::current_dir().map_err(|e| Error::new(format!("the current directory can't be read: {e}")))?;
        let is_copy = |dir: &&Path| ["fly.toml", "Dockerfile", "fly-executor.toml.in"].iter().all(|file| dir.join(file).is_file());
        let dir =
            here.ancestors().find(is_copy).ok_or_else(|| Error::new("run this in a copy of the grotz repository, which it deploys"))?;
        let file = dir.join("fly-executor.toml.in");
        let executor = fs::read_to_string(&file).map_err(|e| Error::new(format!("{} can't be read: {e}", file.display())))?;
        Ok(Self { dir: dir.to_owned(), executor })
    }
}

/// The image that the main machine runs.
pub(crate) struct Image {
    name: String,
    /// Of `/etc/image-id`, which an executor must match.
    id: String,
}

impl Image {
    /// For a dry run that asks `fly` nothing.
    pub(crate) fn stand_in() -> Self {
        Self { name: "IMAGE".to_owned(), id: "IMAGE_ID".to_owned() }
    }
}

/// An executor as it is to be.
pub(crate) struct Executor<'a> {
    pub(crate) app: &'a Secret,
    pub(crate) main: &'a Secret,
    pub(crate) image: &'a Image,
    pub(crate) volume: &'a str,
    pub(crate) cache: u64,
    /// Its first start deletes what the volume has from when it was a main machine's.
    pub(crate) drop_main_data: bool,
}

impl Executor<'_> {
    fn main_host(&self) -> String {
        format!("{}.internal", self.main.expose())
    }

    fn dropping(&self) -> &'static str {
        if self.drop_main_data { "yes" } else { "" }
    }

    /// Whether `machine` is this already.
    pub(crate) fn is(&self, machine: &Machine) -> bool {
        !machine.private_ip.is_empty()
            && machine.env("ROLE") == "executor"
            && machine.env("MAIN_HOST") == self.main_host()
            && machine.env("MAIN_IMAGE_ID") == self.image.id
            && machine.env("CACHE_BYTES") == self.cache.to_string()
            && machine.env("DROP_MAIN_DATA") == self.dropping()
            && machine.image_name() == without_digest(&self.image.name)
    }

    /// `fly-executor.toml.in` with this in its fields.
    fn config(&self, template: &str) -> Result<String> {
        let fields = [
            ("app = ", self.app.expose().to_owned()),
            ("  MAIN_HOST = ", self.main_host()),
            ("  EXECUTOR_NAME = ", format!("{}.internal", self.app.expose())),
            ("  MAIN_IMAGE_ID = ", self.image.id.clone()),
            ("  CACHE_BYTES = ", self.cache.to_string()),
            ("  DROP_MAIN_DATA = ", self.dropping().to_owned()),
            ("  source = ", self.volume.to_owned()),
        ];
        let mut filled = [0; 7];
        let mut text = String::new();
        for line in template.lines() {
            match fields.iter().position(|(field, _)| line.starts_with(field)) {
                Some(at) => {
                    filled[at] += 1;
                    let (field, value) = &fields[at];
                    text.extend([field, "\"", value, "\"\n"]);
                }
                None => text.extend([line, "\n"]),
            }
        }
        if filled != [1; 7] {
            return Err(Error::new("fly-executor.toml.in lacks a field that this fills, or has one twice"));
        }
        if text.contains(LEFT) {
            return Err(Error::new("fly-executor.toml.in has a field that this doesn't fill"));
        }
        Ok(text)
    }
}

/// How much of a volume the cache may take: 85% less the room for actions. The rest is for the file system itself, what it
/// keeps for root, and logs. Of 40 GB that is 30.
pub(crate) fn cache_bytes(gigabytes: u64) -> Result<u64> {
    let bytes = (gigabytes.saturating_mul(85 * GIB) / 100).saturating_sub(EXEC_SPACE);
    if bytes < 10 * GIB {
        return Err(Error::new(format!("a volume of {gigabytes} GB is too small for an executor")));
    }
    Ok(bytes)
}

/// What the main machine must know of its executors. Secrets, not [env]: they must outlive its next deploy. Without
/// executors it closes the link.
pub(crate) struct Link([(&'static str, String); 3]);

impl Link {
    pub(crate) fn to(executors: &[(&Secret, String)]) -> Self {
        let joined = |each: &dyn Fn(&(&Secret, String)) -> String| executors.iter().map(each).collect::<Vec<_>>().join(",");
        Self([
            ("PRIVATE_PORTS", if executors.is_empty() { String::new() } else { PORTS.to_owned() }),
            ("PRIVATE_ALLOW", joined(&|(_, address)| address.clone())),
            ("EXECUTORS", joined(&|(app, _)| format!("{}.flycast", app.expose()))),
        ])
    }

    /// As the state files keep it, to know whether it was set already.
    pub(crate) fn line(&self) -> String {
        self.0.iter().map(|(name, value)| format!("{name}={value}")).collect::<Vec<_>>().join(" ")
    }
}

pub(crate) struct Apps<'s> {
    settings: &'s Settings,
    fly: Fly,
    dry: bool,
}

impl<'s> Apps<'s> {
    /// What `fly` says is shown without `secrets`.
    pub(crate) fn new(settings: &'s Settings, dry: bool, secrets: Vec<Secret>) -> Self {
        Self { settings, fly: Fly::new(settings.fly.clone(), secrets), dry }
    }

    pub(crate) fn hide(&mut self, secret: &Secret) {
        self.fly.hide(secret);
    }

    /// `fly ARGS...`, which changes something.
    pub(crate) fn change(&self, args: &[&str]) -> Result<()> {
        if self.dry {
            return say(&format!("fly {}\n", args.iter().map(|arg| quoted(arg)).collect::<Vec<_>>().join(" ")));
        }
        self.fly.read(args).map(drop)
    }

    fn set(&self, app: &Secret, when: When, secrets: &[(&str, &Secret)], shown: &str) -> Result<()> {
        if self.dry {
            let stage = if when == When::NextDeploy { "--stage " } else { "" };
            return say(&format!("fly secrets import {stage}--app {} # {shown}\n", quoted(app.expose())));
        }
        self.fly.set_secrets(app, when, secrets)
    }

    pub(crate) fn set_key(&self, app: &Secret, when: When, key: &Secret) -> Result<()> {
        self.set(app, when, &[("GROTZ_KEY", key)], "GROTZ_KEY=<redacted>")
    }

    /// This restarts the main machine.
    pub(crate) fn set_link(&self, main: &Secret, link: &Link) -> Result<()> {
        let values = link.0.each_ref().map(|(name, value)| (*name, Secret::new(value)));
        self.set(main, When::Now, &values.each_ref().map(|(name, value)| (*name, value)), &link.line())
    }

    pub(crate) fn wait_idle(&self, app: &Secret) -> Result<()> {
        if self.dry {
            return say(&format!("# wait until no machine of {} runs\n", app.expose()));
        }
        if self.settings.now { Ok(()) } else { idle::wait(&self.fly, app, self.settings.pause) }
    }

    fn ask<T>(&self, args: &[&str], read: impl Fn(&str) -> Option<T>, what: &str) -> Result<T> {
        let why = format!("{what} can't be listed");
        let answer = self.fly.read(args).map_err(|e| e.meaning(&*why))?;
        read(&answer).ok_or_else(|| Error::new(format!("{why}: fly's answer isn't understood")))
    }

    /// The apps that this account sees.
    pub(crate) fn list(&self) -> Result<Vec<Listed>> {
        self.ask(&["apps", "list", "--json"], answers::apps, "the apps")
    }

    /// Whether `app` is there. An app that isn't listed may only be out of this account's sight, so `main` must be.
    pub(crate) fn exists(&self, app: &Secret, main: &Secret) -> Result<bool> {
        let apps = self.list()?;
        if !apps.iter().any(|listed| listed.name == main.expose()) {
            return Err(Error::new("the main app isn't among the apps this fly sees; sign in to its account"));
        }
        Ok(apps.iter().any(|listed| listed.name == app.expose()))
    }

    /// The app's one machine, if it has one.
    pub(crate) fn machine(&self, app: &Secret) -> Result<Option<Machine>> {
        let machines = self.ask(&["machine", "list", "--app", app.expose(), "--json"], answers::machines, "an app's machines")?;
        one(machines, "an app has more than one machine; this is for apps with one")
    }

    /// The app's one volume, if it has one.
    pub(crate) fn volume(&self, app: &Secret) -> Result<Option<Volume>> {
        let volumes = self.ask(&["volumes", "list", "--app", app.expose(), "--json"], answers::volumes, "an app's volumes")?;
        one(volumes, "an app has more than one volume; remove those that its machine doesn't use first")
    }

    pub(crate) fn addresses(&self, app: &Secret) -> Result<Vec<Address>> {
        self.ask(&["ips", "list", "--app", app.expose(), "--json"], answers::addresses, "an app's addresses")
    }

    /// Gives the app a private flycast address, where the main machine wakes it, and takes away every other.
    pub(crate) fn only_private(&self, app: &Secret) -> Result<()> {
        let addresses = self.addresses(app)?;
        if !addresses.iter().any(|address| address.private) {
            self.add_private(app)?;
        }
        addresses.iter().filter(|a| !a.private).try_for_each(|a| self.change(&["ips", "release", &a.address, "--app", app.expose()]))
    }

    pub(crate) fn add_private(&self, app: &Secret) -> Result<()> {
        self.change(&["ips", "allocate-v6", "--private", "--app", app.expose()])
    }

    /// Removes every secret but the key. They go with the next deploy.
    pub(crate) fn only_key(&self, app: &Secret) -> Result<()> {
        let names = self.ask(&["secrets", "list", "--app", app.expose(), "--json"], answers::names, "an app's secrets")?;
        let mut args: Vec<&str> = names.iter().map(String::as_str).filter(|name| *name != "GROTZ_KEY").collect();
        if args.is_empty() {
            return Ok(());
        }
        args.splice(..0, ["secrets", "unset", "--stage", "--app", app.expose()]);
        self.change(&args)
    }

    pub(crate) fn create(&self, app: &Secret) -> Result<()> {
        let mut args = vec!["apps", "create", app.expose()];
        args.extend(self.settings.org.as_deref().into_iter().flat_map(|org| ["--org", org]));
        self.change(&args)
    }

    pub(crate) fn create_volume(&self, app: &Secret) -> Result<()> {
        let (name, size) = NEW_VOLUME;
        self.change(&["volumes", "create", name, "--app", app.expose(), "--region", "iad", "--size", &size.to_string(), "--yes"])
    }

    /// Makes what an executor of `main` needs before it is deployed, and reads its volume and machine. What is there
    /// already stays, so a run that stopped half way is finished by the next. An app that `was_main` is never made again:
    /// its volume has what is to be kept.
    pub(crate) fn prepare(&self, app: &Secret, main: &Secret, was_main: bool) -> Result<(Volume, Option<Machine>)> {
        let new_volume = || Volume { name: NEW_VOLUME.0.to_owned(), gigabytes: NEW_VOLUME.1 };
        if !self.exists(app, main)? {
            if was_main {
                let file = self.settings.pool.display();
                return Err(Error::new(format!("an adopted app is gone from Fly; take it out of {file}")));
            }
            self.create(app)?;
            if self.dry {
                self.add_private(app)?;
                self.create_volume(app)?;
                return Ok((new_volume(), None));
            }
        }
        // Before the deploy, which would give an app without an address a public one.
        self.only_private(app)?;
        let volume = match self.volume(app)? {
            Some(volume) => volume,
            None if was_main => return Err(Error::new("an adopted app has no volume")),
            None => {
                self.create_volume(app)?;
                new_volume()
            }
        };
        if was_main {
            // The database, the private link and the executors it had as a main machine.
            self.only_key(app)?;
        }
        Ok((volume, self.machine(app)?))
    }

    /// Removes the app with its machines, volumes and addresses, for good.
    pub(crate) fn destroy(&self, app: &Secret) -> Result<()> {
        self.change(&["apps", "destroy", app.expose(), "--yes"])
    }

    /// Deploys a main app from `copy`, once nobody builds on it.
    pub(crate) fn deploy_main(&self, app: &Secret, copy: &Copy) -> Result<()> {
        self.wait_idle(app)?;
        let dir = copy.dir.to_str().ok_or_else(|| Error::new("the path of this copy of the repository is not text"))?;
        eprintln!("grotz: deploying the copy in {dir}");
        let config = format!("{dir}/fly.toml");
        self.change(&["deploy", "--local-only", "--ha=false", "--app", app.expose(), "--config", &config, "--yes", dir])
    }

    /// Deploys an executor and doesn't wait for anything.
    pub(crate) fn deploy_executor(&self, executor: &Executor<'_>, copy: &Copy) -> Result<()> {
        let scratch = Scratch::new()?;
        let file = scratch.file("executor.toml");
        let failed = |e| Error::new(format!("{} can't be written: {e}", file.display()));
        fs::write(&file, executor.config(&copy.executor)?).map_err(failed)?;
        let config = file.to_str().ok_or_else(|| Error::new("the path for temporary files is not text"))?;
        let (app, image) = (executor.app.expose(), &*executor.image.name);
        self.change(&["deploy", "--app", app, "--config", config, "--image", image, "--ha=false", "--yes"])
    }

    /// The private address of an executor that was just deployed.
    pub(crate) fn address(&self, app: &Secret) -> Result<String> {
        if self.dry {
            return Ok("ADDRESS".to_owned());
        }
        let mut last = None;
        for look in 0..60 {
            self.pause(look);
            match self.machine(app) {
                Ok(Some(machine)) if !machine.private_ip.is_empty() => return Ok(machine.private_ip),
                Ok(_) => last = None,
                Err(error) => last = Some(error),
            }
        }
        let why = "an executor has no private address";
        Err(last.map_or_else(|| Error::new(why), |error| error.and(why)))
    }

    /// What the main machine runs.
    pub(crate) fn image(&self, main: &Secret) -> Result<Image> {
        let machine = self.machine(main)?.filter(|machine| !machine.image.is_empty());
        let machine = machine.ok_or_else(|| Error::new("the main machine can't be read"))?;
        // From the image itself if it was built here, which wakes nothing.
        let local = [&*machine.image, machine.image_name()].into_iter().find_map(|name| local_image_id(name).transpose()).transpose()?;
        let id = match local {
            Some(id) => id,
            None if self.dry => {
                say("# start the main machine and read its image id over ssh\n")?;
                "IMAGE_ID".to_owned()
            }
            None => self.remote_image_id(main, &machine.id)?,
        };
        Ok(Image { name: machine.image, id })
    }

    fn remote_image_id(&self, main: &Secret, machine: &str) -> Result<String> {
        let app = main.expose();
        // It fails if the machine runs already; the next command tells.
        let _ = self.fly.read(&["machine", "start", machine, "--app", app]);
        self.change(&["machine", "wait", machine, "--app", app, "--state", "started", "--wait-timeout", "2m"])
            .map_err(|e| e.meaning("the main machine did not start, so its image id can't be read"))?;
        // ssh can refuse for a while after the machine reports started.
        for look in 0..12 {
            self.pause(look);
            let said = self.fly.read(&["ssh", "console", "--app", app, "-C", "sha256sum /etc/image-id"]);
            let id = |line: &str| line.get(..64).filter(|id| id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))).map(str::to_owned);
            if let Some(id) = said.ok().and_then(|text| text.lines().filter_map(id).next_back()) {
                return Ok(id);
            }
        }
        Err(Error::new("the main machine's image id can't be read"))
    }

    fn pause(&self, look: u32) {
        if look > 0 {
            #[expect(clippy::disallowed_methods, reason = "fly has no event for these")]
            thread::sleep(self.settings.short_pause());
        }
    }
}

/// The only one of `all`, if there is any. `many` is what it means that there are more.
fn one<T>(mut all: Vec<T>, many: &str) -> Result<Option<T>> {
    if all.len() > 1 { Err(Error::new(many)) } else { Ok(all.pop()) }
}

/// The id of an image that Docker has here, or `None` if it has none of this name.
fn local_image_id(image: &str) -> Result<Option<String>> {
    let docker = |args: &[&str]| {
        let done = uninterrupted(|| Command::new("docker").args(args).stdin(Stdio::null()).stderr(Stdio::null()).output());
        done.ok().filter(|output| output.status.success()).map(|output| String::from_utf8_lossy(&output.stdout).trim().to_owned())
    };
    let Some(container) = docker(&["create", "--pull", "never", "--platform", "linux/amd64", image]) else { return Ok(None) };
    let scratch = Scratch::new()?;
    let file = scratch.file("image-id");
    let _ = docker(&["cp", &format!("{container}:/etc/image-id"), &file.display().to_string()]);
    let _ = docker(&["rm", &container]);
    let id = fs::read(&file).ok().filter(|bytes| !bytes.is_empty());
    Ok(id.map(|bytes| hex(digest(&SHA256, &bytes).as_ref())))
}

/// A name for a new executor. It is hidden from whoever doesn't know it, as half of an address is.
pub(crate) fn new_name() -> Result<Secret> {
    Ok(Secret::new(format!("grotz-exec-{}", random_hex::<6>()?)))
}

/// The apps in a list with commas, or `None` if it has anything that isn't one, or one twice. An empty list has none.
pub(crate) fn parse_apps(text: &str) -> Option<Vec<Secret>> {
    if text.is_empty() {
        return Some(Vec::new());
    }
    let apps: Vec<Secret> = text.split(',').map(app_name).collect::<Option<_>>()?;
    let twice = apps.iter().enumerate().any(|(i, app)| apps[..i].contains(app));
    (!twice).then_some(apps)
}

pub(crate) fn join_apps(apps: &[Secret]) -> String {
    apps.iter().map(Secret::expose).collect::<Vec<_>>().join(",")
}

#[cfg(test)]
mod tests {
    use super::*;

    const TEMPLATE: &str = include_str!("../../../fly-executor.toml.in");

    #[test]
    fn the_cache_leaves_room_for_actions_and_the_file_system() {
        for (volume, cache) in [(40, 30), (100, 81), (400, 336)] {
            assert_eq!(cache_bytes(volume), Ok(cache * GIB), "{volume} GB");
        }
        assert!(cache_bytes(16).is_err() && cache_bytes(0).is_err());
    }

    #[test]
    fn every_field_of_the_template_is_filled_once() {
        let (app, main) = (Secret::new("grotz-e"), Secret::new("grotz-m"));
        let image = Image { name: "registry/a:1@sha256:1".to_owned(), id: "abc".to_owned() };
        let executor = Executor { app: &app, main: &main, image: &image, volume: "v", cache: 7, drop_main_data: true };
        let config = executor.config(TEMPLATE).unwrap();
        for line in [
            "app = \"grotz-e\"",
            "  MAIN_HOST = \"grotz-m.internal\"",
            "  EXECUTOR_NAME = \"grotz-e.internal\"",
            "  MAIN_IMAGE_ID = \"abc\"",
            "  CACHE_BYTES = \"7\"",
            "  DROP_MAIN_DATA = \"yes\"",
            "  source = \"v\"",
        ] {
            assert_eq!(config.lines().filter(|l| *l == line).count(), 1, "{line}");
        }
        assert_eq!(config.lines().count(), TEMPLATE.lines().count());
        assert!(executor.config(&TEMPLATE.replace("  source = ", "  sauce = ")).is_err(), "a field is missing");
        assert!(executor.config(&format!("{TEMPLATE}  NEW = \"{LEFT}\"\n")).is_err(), "a field is left");
    }

    #[test]
    fn a_list_of_apps_is_read_whole_or_not_at_all() {
        assert_eq!(parse_apps(""), Some(vec![]));
        assert_eq!(parse_apps("a,b-1"), Some(vec![Secret::new("a"), Secret::new("b-1")]));
        for bad in ["a,", ",a", "a,,b", "a, b", "a,a", "-a", "A", "a\n"] {
            assert_eq!(parse_apps(bad), None, "{bad:?}");
        }
    }
}
