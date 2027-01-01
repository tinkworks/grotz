//! Takes the steps of a plan.

use crate::error::{Error, Result};
use crate::files;
use crate::fly::{Fly, When};
use crate::idle;
use crate::plan::{Seen, Step};
use crate::secret::Secret;
use crate::settings::Settings;
use crate::tenants::{Marker, Markers};

/// What a step changes: the files and the app, or a model of them in a test.
pub(crate) trait World {
    /// Takes a step that changes something, or waits.
    fn step(&mut self, step: &Step) -> Result<()>;
    /// The markers on the app now.
    fn markers(&mut self) -> Result<Markers>;
}

/// Where the steps stopped.
#[derive(Debug)]
pub(crate) struct Stopped<'s> {
    pub(crate) step: &'s Step,
    pub(crate) error: Error,
    /// After a `SetSecret` with a marker, or its check: what the app shows of it, if it could be asked.
    pub(crate) seen: Option<Seen>,
}

/// Takes the steps in order, up to the first that fails.
pub(crate) fn take<'s>(steps: &'s [Step], world: &mut impl World) -> Result<(), Stopped<'s>> {
    steps.iter().try_for_each(|step| take_one(step, world))
}

/// Every change of state passes here, and nowhere else. A run's states for `tlala trace` are written here: one before
/// the first step, and one after each.
pub(crate) fn take_one<'s>(step: &'s Step, world: &mut impl World) -> Result<(), Stopped<'s>> {
    let halt = |error, seen| Err(Stopped { step, error, seen });
    match step {
        Step::CheckBefore(new) => match world.markers() {
            Ok(now) if new.unexpected(&now).next().is_none() => Ok(()),
            Ok(now) => halt(Error::new(format!("another machine is changing the app's list: {}", listed(new.unexpected(&now)))), None),
            Err(error) => halt(error, None),
        },
        Step::CheckAfter(new) => match world.markers().map(|now| (new.seen(&now), now)) {
            Ok((Seen::Set, _)) => Ok(()),
            Ok((Seen::NotSet, _)) => halt(Error::new("fly set the secrets, but doesn't list them yet"), Some(Seen::NotSet)),
            Ok((Seen::Clash, now)) => {
                let why = format!("another machine set its list too: {}", listed(new.others(&now)));
                halt(Error::new(why), Some(Seen::Clash))
            }
            Err(error) => halt(error, None),
        },
        // To remove one that isn't there could fail.
        Step::RemoveMarkers { old, late } if !late.is_empty() => {
            let now = world.markers().or_else(|error| halt(error, None).map(|()| Markers::new()))?;
            let old: Markers = old | &(late & &now);
            if old.is_empty() {
                return Ok(());
            }
            world.step(&Step::RemoveMarkers { old, late: Markers::new() }).or_else(|error| halt(error, None))
        }
        _ => world.step(step).or_else(|error| {
            // `fly` also fails after it has set a secret, when it can't restart the machine. So look.
            let Step::SetSecret { marker: Some(new), .. } = step else { return halt(error, None) };
            let seen = world.markers().ok().map(|now| new.seen(&now));
            halt(error, seen)
        }),
    }
}

fn listed<'m>(markers: impl Iterator<Item = &'m Marker>) -> String {
    markers.map(Marker::to_string).collect::<Vec<_>>().join(" ")
}

/// The files here, and the app on Fly.
pub(crate) struct Live<'s> {
    pub(crate) settings: &'s Settings,
    pub(crate) fly: Fly,
    pub(crate) app: Secret,
}

impl World for Live<'_> {
    fn step(&mut self, step: &Step) -> Result<()> {
        match step {
            Step::KeepRoot { file, root } => files::create(file, &format!("{}\n", root.expose())),
            Step::WriteTenants(tenants) => files::replace(&self.settings.tenants, &tenants.to_string()),
            Step::WaitUntilIdle => {
                eprintln!("grotz: setting a secret restarts the machine, so waiting until it sleeps (GROTZ_DEPLOY_NOW=1 doesn't)");
                idle::wait(&self.fly, &self.app, self.settings.pause)
            }
            // `take_one` does these, with `markers`.
            Step::CheckBefore(_) | Step::CheckAfter(_) => Ok(()),
            Step::SetSecret { name, value, marker } => {
                let marker = marker.as_ref().map(|new| new.marker.to_string());
                // Its name says it all.
                let nothing = Secret::new("1");
                let marker = marker.as_deref().map(|name| (name, &nothing));
                self.fly.set_secrets(&self.app, When::Now, &[Some((*name, value)), marker].into_iter().flatten().collect::<Vec<_>>())
            }
            // `take_one` has looked which of the others are there.
            Step::RemoveMarkers { old, .. } => self.fly.unset_secrets(&self.app, &old.iter().map(Marker::to_string).collect::<Vec<_>>()),
        }
    }

    fn markers(&mut self) -> Result<Markers> {
        look(&self.fly, &self.app).map(|(_, markers)| markers)
    }
}

/// The names of the app's secrets, and the markers among them.
pub(crate) fn look(fly: &Fly, app: &Secret) -> Result<(Vec<String>, Markers)> {
    let names = fly.secret_names(app)?;
    let markers = Marker::among(&names).map_err(|name| Error::new(format!("the app has a secret {name}, which grotz didn't make")))?;
    Ok((names, markers))
}
