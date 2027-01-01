//! Runs the built program with a stand-in for `fly` (the file `fly` here).

#![expect(clippy::unwrap_used, reason = "these are tests, and clippy only knows that of functions marked as one")]

mod own;
mod pool;
mod stopped;
mod tenant;
mod workflow;

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output, Stdio};

/// The main app, and the keys that no output may have.
const MAIN: &str = "grotz-main";
const KEY: &str = "SECRETKEY";

const MACHINE: &str = r#"[{"id":"m","state":"stopped","config":{"image":"registry/main:0","env":{"IDLE_MINUTES":"10"}}}]"#;

/// The copy of the repository that the tests are in.
fn repository() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("../..").canonicalize().unwrap()
}

fn write_program(path: &Path, text: &str) {
    fs::write(path, text).unwrap();
    fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
}

/// Fly with its apps, and the home directories of those who use it.
struct Fly(PathBuf);

/// What a command said, and what it asked of `fly`.
struct Ran {
    ok: bool,
    out: String,
    err: String,
    log: String,
}

impl Fly {
    /// With the main app, which has a volume and runs `registry/main:0`.
    fn new(test: &str) -> Self {
        let fly = Self(Path::new(env!("CARGO_TARGET_TMPDIR")).join(test));
        let _ = fs::remove_dir_all(&fly.0);
        fs::create_dir_all(fly.0.join("apps")).unwrap();
        fs::create_dir(fly.0.join("bin")).unwrap();
        write_program(&fly.0.join("bin/fly"), include_str!("fly"));
        // No image is here but in the directory `image`, as /etc/image-id.
        let docker = "#!/bin/bash\n[[ -e $FAKE/image-id ]] || exit 1\ncase $1 in\n  create) echo c ;;\n  cp) cp \"$FAKE/image-id\" \"$3\" ;;\nesac\n";
        write_program(&fly.0.join("bin/docker"), docker);
        fly.app(MAIN, MACHINE, r#"[{"name":"data","size_gb":200}]"#);
        fly
    }

    /// Makes an app with public addresses and a main app's secrets.
    fn app(&self, name: &str, machine: &str, volumes: &str) {
        fs::create_dir(self.file(name, "")).unwrap();
        self.set(name, "machine", machine);
        self.set(name, "volumes", volumes);
        self.set(name, "ips", r#"[{"Type":"shared_v4","Address":"66.0.0.1"},{"Type":"v6","Address":"2a09::1"}]"#);
        self.set(name, "secrets", r#"[{"name":"GROTZ_KEY"},{"name":"DATABASE_URL"},{"name":"EXECUTORS"}]"#);
    }

    fn file(&self, app: &str, name: &str) -> PathBuf {
        self.0.join("apps").join(app).join(name)
    }

    fn get(&self, app: &str, name: &str) -> String {
        fs::read_to_string(self.file(app, name)).unwrap()
    }

    fn set(&self, app: &str, name: &str, text: &str) {
        fs::write(self.file(app, name), text).unwrap();
    }

    fn change(&self, app: &str, name: &str, from: &str, to: &str) {
        let text = self.get(app, name);
        assert!(text.contains(from), "{text}");
        self.set(app, name, &text.replace(from, to));
    }

    fn has(&self, app: &str) -> bool {
        self.file(app, "").exists()
    }

    /// The app is there or not, as somebody sees it who is signed in to another account.
    fn hide(&self, app: &str) {
        fs::rename(self.file(app, ""), self.0.join("hidden")).unwrap();
    }

    fn unhide(&self, app: &str) {
        fs::rename(self.0.join("hidden"), self.file(app, "")).unwrap();
    }

    /// A machine that has the main app's name and key.
    fn home(&self, name: &str) -> Home<'_> {
        let home = Home { fly: self, dir: self.0.join(name) };
        fs::create_dir_all(home.config("")).unwrap();
        home.write("app", &format!("{MAIN}\n"));
        home.write("key", &format!("{KEY}\n"));
        home
    }
}

struct Home<'f> {
    fly: &'f Fly,
    dir: PathBuf,
}

impl Home<'_> {
    fn config(&self, name: &str) -> PathBuf {
        self.dir.join(".config/grotz").join(name)
    }

    fn write(&self, name: &str, text: &str) {
        fs::create_dir_all(self.config(name).parent().unwrap()).unwrap();
        fs::write(self.config(name), text).unwrap();
    }

    fn read(&self, name: &str) -> String {
        fs::read_to_string(self.config(name)).unwrap()
    }

    /// Runs `grotz ARGS` in the copy of the repository.
    fn run(&self, args: &str) -> Ran {
        self.run_with(args, &[])
    }

    /// As [`run`](Self::run), with these variables. `GROTZ_TEST_IN` is another directory to run it in.
    fn run_with(&self, args: &str, env: &[(&str, &str)]) -> Ran {
        let log = self.fly.0.join("log");
        fs::write(&log, "").unwrap();
        let mut command = Command::new(env!("CARGO_BIN_EXE_grotz"));
        command.args(args.split(' ')).current_dir(repository()).stdin(Stdio::null()).env_clear();
        command.env("PATH", format!("{}:/usr/bin:/bin", self.fly.0.join("bin").display())).env("HOME", &self.dir);
        command.env("FAKE", &self.fly.0).env("GROTZ_LOOK_SECONDS", "0").env("TMPDIR", &self.fly.0);
        for (name, value) in env {
            if *name == "GROTZ_TEST_IN" {
                command.current_dir(value)
            } else {
                command.env(name, value)
            };
        }
        let Output { status, stdout, stderr } = command.output().unwrap();
        let [out, err] = [stdout, stderr].map(|bytes| String::from_utf8(bytes).unwrap());
        let ran = Ran { ok: status.success(), out, err, log: fs::read_to_string(log).unwrap() };
        assert!(!ran.err.contains("panicked"), "{ran}");
        // Whatever happens, no secret is an argument, where `ps` shows it.
        let arguments = ran.log.lines().filter(|line| !line.starts_with("  stdin: "));
        let root = fs::read_to_string(self.config("root")).unwrap_or_else(|_| KEY.to_owned());
        for secret in [KEY, root.trim_end()] {
            assert!(arguments.clone().all(|line| !line.contains(secret)), "a secret is an argument: {ran}");
        }
        let left = fs::read_dir(&self.fly.0).unwrap().any(|file| file.unwrap().file_name().to_string_lossy().starts_with("scratch-"));
        assert!(!left, "temporary files are left: {ran}");
        ran
    }

    /// As [`run`](Self::run), for a command that must succeed.
    fn ok(&self, args: &str) -> Ran {
        let ran = self.run(args);
        assert!(ran.ok, "{args}: {ran}");
        ran
    }

    /// As [`run_with`](Self::run_with), for a command that must fail and say this.
    fn fails(&self, args: &str, env: &[(&str, &str)], why: &str) -> Ran {
        let ran = self.run_with(args, env);
        assert!(!ran.ok && ran.err.contains(why), "{args} doesn't fail with {why:?}: {ran}");
        ran
    }
}

impl Ran {
    /// How many calls of `fly` begin with this.
    fn calls(&self, call: &str) -> usize {
        self.log.lines().filter(|line| line.starts_with(call)).count()
    }

    /// Whether anything but reading was asked of `fly`. To read the main machine's image id can wake it.
    fn changed(&self) -> bool {
        let reads = |line: &str| line.split(' ').nth(1) == Some("list") || wakes(line);
        self.log.lines().any(|line| !reads(line))
    }

    fn sent(&self, line: &str) -> bool {
        self.log.lines().any(|l| l.strip_prefix("  stdin: ") == Some(line))
    }
}

fn wakes(line: &str) -> bool {
    ["machine start ", "machine wait ", "ssh console "].iter().any(|call| line.starts_with(call))
}

impl std::fmt::Display for Ran {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "ok: {}\n--- out\n{}--- err\n{}--- fly\n{}", self.ok, self.out, self.err, self.log)
    }
}
