//! The state files: for the owner only (mode 600), replaced whole or not at all, and changed by one command at a time.
//!
//! What is in them is secret or can't be made again, so nothing is overwritten in place.

use std::fs::{self, DirBuilder, File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::sync::{Mutex, MutexGuard, PoisonError};
use std::{env, process, thread};

use signal_hook::consts::{SIGHUP, SIGINT, SIGTERM};
use signal_hook::iterator::Signals;

use crate::error::{Error, Result};
use crate::secret::random_hex;

/// What must not be left behind.
struct Held {
    lock: Option<PathBuf>,
    scratch: Option<PathBuf>,
}

/// Whoever has this mutex isn't interrupted: a signal waits for it.
static HELD: Mutex<Held> = Mutex::new(Held { lock: None, scratch: None });

fn held() -> MutexGuard<'static, Held> {
    HELD.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Runs `f` to its end also when a signal comes, which then takes effect after it. Without this, the lock could be
/// given back while `fly` still sets a secret, and the next command's newer list could be overwritten with this one.
pub(crate) fn uninterrupted<T>(f: impl FnOnce() -> T) -> T {
    let _held = held();
    f()
}

/// One change at a time: two at once could lose a revocation, or an executor. It is a directory beside the file.
pub(crate) struct Lock(());

impl Lock {
    pub(crate) fn take(file: &Path) -> Result<Self> {
        make_parent(file)?;
        let lock = beside(file, ".lock");
        give_back_on_signals()?;
        let mut held = held();
        fs::create_dir(&lock).map_err(|e| {
            if e.kind() == io::ErrorKind::AlreadyExists {
                let (file, lock) = (file.display(), lock.display());
                Error::new(format!("another grotz is changing {file}; if none is running, remove the directory {lock}"))
            } else {
                failed("made", &lock, &e)
            }
        })?;
        held.lock = Some(lock);
        Ok(Self(()))
    }
}

impl Drop for Lock {
    fn drop(&mut self) {
        give_back(&mut held());
    }
}

fn give_back(held: &mut Held) {
    if let Some(lock) = held.lock.take()
        && let Err(e) = fs::remove_dir(&lock)
    {
        eprintln!("{}", failed("removed", &lock, &e));
    }
}

/// A directory for files that another program reads or writes, for the owner only. There is one at most.
pub(crate) struct Scratch(PathBuf);

impl Scratch {
    pub(crate) fn new() -> Result<Self> {
        #[expect(clippy::disallowed_methods, reason = "this is no test")]
        // Not named as an app is, since `fly` may say it in a public log.
        let dir = env::temp_dir().join(format!("scratch-{}", random_hex::<16>()?));
        let mut held = held();
        DirBuilder::new().mode(0o700).create(&dir).map_err(|e| failed("made", &dir, &e))?;
        held.scratch = Some(dir.clone());
        Ok(Self(dir))
    }

    pub(crate) fn file(&self, name: &str) -> PathBuf {
        self.0.join(name)
    }
}

impl Drop for Scratch {
    fn drop(&mut self) {
        clear(&mut held());
    }
}

fn clear(held: &mut Held) {
    if let Some(dir) = held.scratch.take()
        && let Err(e) = fs::remove_dir_all(&dir)
    {
        eprintln!("{}", failed("removed", &dir, &e));
    }
}

/// Ctrl-C is how one stops waiting for the machine to sleep, and it must not leave the lock.
fn give_back_on_signals() -> Result<()> {
    let mut signals = Signals::new([SIGHUP, SIGINT, SIGTERM]).map_err(|e| Error::new(format!("signals can't be handled: {e}")))?;
    thread::spawn(move || {
        if let Some(signal) = signals.forever().next() {
            let mut held = held();
            give_back(&mut held);
            clear(&mut held);
            eprintln!("grotz: interrupted; if it was changing something, run the same command again to finish");
            process::exit(128 + signal);
        }
    });
    Ok(())
}

/// The file's text, or `None` if there is no such file.
pub(crate) fn read(path: &Path) -> Result<Option<String>> {
    match fs::read_to_string(path) {
        Ok(text) => Ok(Some(text)),
        Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(failed("read", path, &e)),
    }
}

/// As [`read`], for a secret: an error if anybody but its owner may open it.
pub(crate) fn read_secret(path: &Path) -> Result<Option<String>> {
    let mut file = match File::open(path) {
        Ok(file) => file,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(failed("read", path, &e)),
    };
    let about = file.metadata().map_err(|e| failed("read", path, &e))?;
    if !about.is_file() || !matches!(about.permissions().mode() & 0o7777, 0o400 | 0o600) {
        return Err(Error::new(format!("{0} is open to others; chmod 600 it", path.display())));
    }
    let mut text = String::new();
    file.read_to_string(&mut text).map_err(|e| failed("read", path, &e))?;
    Ok(Some(text))
}

/// Replaces the file with `text`, whole or not at all. Only under the [`Lock`].
pub(crate) fn replace(path: &Path, text: &str) -> Result<()> {
    write_beside(path, text, |new| fs::rename(new, path))
}

/// Removes the file. Only under the [`Lock`].
pub(crate) fn remove(path: &Path) -> Result<()> {
    fs::remove_file(path).map_err(|e| failed("removed", path, &e))
}

/// Makes the file with `text`, and never over one that is there. Only under the [`Lock`].
pub(crate) fn create(path: &Path, text: &str) -> Result<()> {
    write_beside(path, text, |new| fs::hard_link(new, path).and_then(|()| fs::remove_file(new)))
}

fn write_beside(path: &Path, text: &str, put: impl FnOnce(&Path) -> io::Result<()>) -> Result<()> {
    make_parent(path)?;
    let new = beside(path, ".new");
    uninterrupted(|| {
        // Left by a run that was killed: the lock says that nobody else writes it now.
        match fs::remove_file(&new) {
            Err(e) if e.kind() != io::ErrorKind::NotFound => return Err(e),
            _ => {}
        }
        let mut file = OpenOptions::new().write(true).create_new(true).mode(0o600).open(&new)?;
        let written = file.write_all(text.as_bytes()).and_then(|()| file.sync_all()).and_then(|()| put(&new));
        if written.is_err() {
            let _ = fs::remove_file(&new);
        }
        written?;
        // The name too is on the disk before anything is done that relies on it.
        File::open(parent(path))?.sync_all()
    })
    .map_err(|e| failed("written", path, &e))
}

fn make_parent(path: &Path) -> Result<()> {
    let dir = parent(path);
    DirBuilder::new().recursive(true).mode(0o700).create(dir).map_err(|e| failed("made", dir, &e))
}

fn parent(path: &Path) -> &Path {
    path.parent().filter(|dir| !dir.as_os_str().is_empty()).unwrap_or(Path::new("."))
}

fn beside(path: &Path, ending: &str) -> PathBuf {
    let mut name = path.as_os_str().to_owned();
    name.push(ending);
    name.into()
}

fn failed(what: &str, path: &Path, error: &io::Error) -> Error {
    Error::new(format!("{} can't be {what}: {error}", path.display()))
}
