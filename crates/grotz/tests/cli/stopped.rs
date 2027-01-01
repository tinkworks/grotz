//! What `grotz tenant` does when it is stopped, and with its files. It has a smaller stand-in for `fly`, which each test
//! gives its own part.

use std::fs;
use std::io::{BufRead, BufReader, Read};
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Output, Stdio};

const ROOT: &str = "0123456789abcdef0123456789abcdef";
const APP: &str = "grotz-hidden";

/// It keeps the names of the app's secrets in the file `names`. `MACHINE` and `IMPORT` are each test's.
const FLY: &str = r#"#!/bin/sh
cd 'HOME'
case "$1 $2" in
  "secrets list")
    printf '['
    comma=
    while read -r name; do printf '%s{"name":"%s"}' "$comma" "$name"; comma=,; done < names
    echo ']' ;;
  "secrets unset")
    for name in "$@"; do grep -vx -e "$name" names > kept; mv kept names; done ;;
  "secrets import") IMPORT ;;
  "machine list") MACHINE ;;
esac
"#;
const ASLEEP: &str = "echo '[]'";
const AWAKE: &str = r#"echo '[{"state":"started"}]'"#;
const KEEP: &str = "sed 's/=.*//' >> names";

struct Home(PathBuf);

impl Home {
    /// An empty `~/.config/grotz` but for the app's name and the root, and a `fly` that does this.
    fn new(test: &str, machine: &str, import: &str) -> Self {
        let home = Self(Path::new(env!("CARGO_TARGET_TMPDIR")).join(test));
        let _ = fs::remove_dir_all(&home.0);
        fs::create_dir_all(home.config("")).unwrap();
        fs::write(home.config("app"), format!("{APP}\n")).unwrap();
        fs::write(home.config("root"), format!("{ROOT}\n")).unwrap();
        fs::set_permissions(home.config("root"), fs::Permissions::from_mode(0o600)).unwrap();
        fs::write(home.0.join("names"), "").unwrap();
        let fly = FLY.replace("HOME", &home.0.display().to_string()).replace("MACHINE", machine).replace("IMPORT", import);
        fs::write(home.0.join("fly"), fly).unwrap();
        fs::set_permissions(home.0.join("fly"), fs::Permissions::from_mode(0o755)).unwrap();
        home
    }

    fn config(&self, name: &str) -> PathBuf {
        self.0.join(".config/grotz").join(name)
    }

    fn command(&self, args: &str) -> Command {
        let mut command = Command::new(env!("CARGO_BIN_EXE_grotz"));
        command.arg("tenant").args(args.split(' ')).env_clear().env("PATH", "/usr/bin:/bin");
        command.env("HOME", &self.0).env("FLY", self.0.join("fly")).stdin(Stdio::null());
        command.stdout(Stdio::piped()).stderr(Stdio::piped());
        command
    }

    fn run(&self, args: &str) -> Output {
        self.command(args).output().unwrap()
    }

    fn list(&self) -> String {
        fs::read_to_string(self.config("revoked")).unwrap()
    }
}

fn err(output: &Output) -> String {
    String::from_utf8_lossy(&output.stderr).into_owned()
}

fn terminate(child: &Child) {
    assert!(Command::new("kill").arg(child.id().to_string()).status().unwrap().success());
}

#[test]
fn stopped_while_it_waits_it_gives_the_lock_back_and_can_be_finished() {
    let home = Home::new("wait", AWAKE, KEEP);
    fs::write(home.config("revoked"), "a/b 0 live\n").unwrap();
    let mut child = home.command("rotate-key a/b").spawn().unwrap();
    let mut lines = BufReader::new(child.stderr.take().unwrap()).lines();
    assert!(lines.any(|line| line.unwrap().contains("a machine is running")));
    assert!(err(&home.run("add c/d")).contains("another grotz is changing"), "the lock is held");
    terminate(&child);
    assert_eq!(child.wait().unwrap().code(), Some(128 + 15));
    assert!(!home.config("revoked.lock").exists());
    assert!(home.list().ends_with(" next\na/b 1 live rotate-key\n"), "{}", home.list());
    assert!(home.command("rotate-key a/b").env("GROTZ_DEPLOY_NOW", "1").status().unwrap().success());
    let marker = fs::read_to_string(home.0.join("names")).unwrap().replace("GROTZ_REVOKED\n", "");
    assert_eq!(home.list(), format!("marker {marker}a/b 1 live\n"));
}

/// Otherwise the next command could set its newer list first, and this `fly` the older one after it.
#[test]
fn stopped_while_fly_sets_a_secret_it_keeps_the_lock_until_that_is_done() {
    let home = Home::new(
        "import",
        ASLEEP,
        "echo started > started; read -r line < go; cat > set; test -d .config/grotz/revoked.lock && echo yes > locked",
    );
    assert!(Command::new("mkfifo").arg(home.0.join("go")).arg(home.0.join("started")).status().unwrap().success());
    fs::write(home.config("revoked"), "a/b 0 live\n").unwrap();
    let mut child = home.command("rotate-key a/b").env("GROTZ_DEPLOY_NOW", "1").spawn().unwrap();
    assert_eq!(fs::read_to_string(home.0.join("started")).unwrap(), "started\n");
    terminate(&child);
    fs::write(home.0.join("go"), "go\n").unwrap();
    child.wait().unwrap();
    assert!(fs::read_to_string(home.0.join("set")).unwrap().starts_with("GROTZ_REVOKED=a/b=1\nGROTZ_LIST_1_"));
    assert_eq!(fs::read_to_string(home.0.join("locked")).unwrap(), "yes\n");
    assert!(!home.config("revoked.lock").exists());
}

#[test]
fn what_fly_says_is_shown_without_the_secrets() {
    let home = Home::new("blot", ASLEEP, "echo \"app $4\"; cat >&2; exit 3");
    fs::write(home.config("revoked"), "a/b 0 live\n").unwrap();
    let output = home.command("init-root").env("GROTZ_DEPLOY_NOW", "1").output().unwrap();
    let err = err(&output);
    assert!(!output.status.success() && output.stdout.is_empty());
    assert!(err.contains("app <redacted>\nGROTZ_ROOT=<redacted>\ngrotz: fly failed, so GROTZ_ROOT may not be set"), "{err}");
    assert!(!err.contains(ROOT) && !err.contains(APP), "{err}");
}

#[test]
fn without_fly_nothing_is_changed_and_it_says_why() {
    let home = Home::new("no-fly", ASLEEP, KEEP);
    fs::remove_file(home.0.join("fly")).unwrap();
    let output = home.run("add a/b");
    assert!(!output.status.success() && !home.config("revoked").exists());
    assert!(err(&output).contains("can't be run: it isn't here, or what runs it isn't. Install it"), "{}", err(&output));
}

#[test]
fn without_a_tenant_the_list_is_empty_and_it_says_how_to_make_one() {
    let home = Home::new("no-tenants", ASLEEP, KEEP);
    let output = home.run("list");
    assert!(output.status.success() && output.stdout.is_empty());
    assert!(err(&output).contains("grotz tenant add OWNER/REPO"), "{}", err(&output));
}

#[test]
fn files_are_for_the_owner_only_and_nothing_else_is_left() {
    let home = Home::new("files", ASLEEP, KEEP);
    // Left by a run that was killed while it wrote.
    fs::write(home.config("revoked.new"), "half a li").unwrap();
    assert!(home.run("add a/b").status.success());
    assert_eq!(home.list(), "a/b 0 live\n");
    assert_eq!(fs::metadata(home.config("revoked")).unwrap().permissions().mode() & 0o777, 0o600);
    let mut names: Vec<_> = fs::read_dir(home.config("")).unwrap().map(|f| f.unwrap().file_name()).collect();
    names.sort();
    assert_eq!(names, ["app", "revoked", "root"]);
}

#[test]
fn a_reader_that_is_gone_is_no_panic() {
    let home = Home::new("pipe", ASLEEP, KEEP);
    let mut child = home.command("add a/b").spawn().unwrap();
    drop(child.stdout.take());
    let mut err = String::new();
    child.stderr.take().unwrap().read_to_string(&mut err).unwrap();
    child.wait().unwrap();
    assert!(!err.contains("panicked"), "{err}");
}

/// As flyctl does when it has saved the secrets and can't restart the machine.
#[test]
fn a_secret_that_was_set_by_a_fly_that_failed_is_not_said_to_be_unset() {
    let home = Home::new("half", ASLEEP, "sed 's/=.*//' >> names; echo 'secrets were updated, but deployment failed' >&2; exit 1");
    fs::write(home.config("revoked"), "a/b 0 live\n").unwrap();
    let output = home.run("remove a/b --yes");
    let text = err(&output);
    assert!(!output.status.success() && text.contains("GROTZ_REVOKED is set, but the change may NOT be live"), "{text}");
    assert!(text.contains("the old key may still work") && !text.contains("not set"), "{text}");
}

/// The same, but another machine has set its list just before.
#[test]
fn a_clash_is_said_when_fly_failed_too() {
    let home = Home::new("half-clash", ASLEEP, "sed 's/=.*//' >> names; echo GROTZ_LIST_1_aa >> names; exit 1");
    fs::write(home.config("revoked"), "a/b 0 live\n").unwrap();
    let text = err(&home.run("remove a/b --yes"));
    assert!(text.contains("another machine changed tenants at the same time") && text.contains("Keep both machines' files"), "{text}");
}

#[test]
fn a_change_whose_old_marker_stays_is_live_for_every_command() {
    let home = Home::new("unset", ASLEEP, KEEP);
    assert!(home.run("add a/b").status.success() && home.run("rotate-key a/b").status.success());
    let good = fs::read_to_string(home.0.join("fly")).unwrap();
    fs::write(home.0.join("fly"), good.replace("\"secrets unset\")", "\"secrets unset\") exit 1 ;;\n  never)")).unwrap();
    let output = home.run("rotate-key a/b");
    assert!(output.status.success() && err(&output).contains("the change is live"), "{}", err(&output));
    let shown = home.run("show a/b");
    assert_eq!((err(&shown), &shown.stdout), (String::new(), &output.stdout));
    assert_eq!(home.run("list").stdout, b"a/b live\n");
    // The next change removes both.
    fs::write(home.0.join("fly"), good).unwrap();
    assert!(home.run("rotate-key a/b").status.success());
    assert_eq!(fs::read_to_string(home.0.join("names")).unwrap().matches("GROTZ_LIST_").count(), 1);
}
