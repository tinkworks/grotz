//! Takes the steps of a plan.

use crate::error::{Error, Result};
use crate::files;
use crate::fly::Fly;
use crate::idle;
use crate::plan::Step;
use crate::secret::Secret;
use crate::settings::Settings;
use crate::tenants::{Marker, Markers};

/// What a step changes: the files and the app, or a model of them in a test.
pub(crate) trait World {
    fn step(&mut self, step: &Step) -> Result<()>;
}

/// Takes the steps in order, up to the first that fails.
///
/// Every change of state passes here, and nowhere else. A run's states for `tlala trace` are written here: one before
/// the first step, and one after each. A `SetSecret` that failed may have been done or not: `fly` doesn't say.
pub(crate) fn take<'s>(steps: &'s [Step], world: &mut impl World) -> Result<(), (&'s Step, Error)> {
    for step in steps {
        world.step(step).map_err(|error| (step, error))?;
    }
    Ok(())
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
            Step::CheckMarkers { expected, .. } => {
                let (_, markers) = look(&self.fly, &self.app)?;
                if markers == *expected {
                    return Ok(());
                }
                let names: Vec<String> = markers.symmetric_difference(expected).map(Marker::to_string).collect();
                Err(Error::new(format!("another command is changing the app's list: {}", names.join(" "))))
            }
            Step::SetSecret { name, value, marker } => {
                let marker = marker.as_ref().map(Marker::to_string);
                // Its name says it all.
                let nothing = Secret::new("1");
                let marker = marker.as_deref().map(|name| (name, &nothing));
                self.fly.set_secrets(&self.app, &[Some((*name, value)), marker].into_iter().flatten().collect::<Vec<_>>())
            }
            Step::RemoveMarkers(markers) => self.fly.unset_secrets(&self.app, &markers.iter().map(Marker::to_string).collect::<Vec<_>>()),
        }
    }
}

/// The names of the app's secrets, and the markers among them.
pub(crate) fn look(fly: &Fly, app: &Secret) -> Result<(Vec<String>, Markers)> {
    let names = fly.secret_names(app)?;
    let markers = Marker::among(&names).map_err(|name| Error::new(format!("the app has a secret {name}, which grotz didn't make")))?;
    Ok((names, markers))
}
