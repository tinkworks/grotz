//! The list file: every tenant, its generation and whether it is revoked. Fly can't give a secret back, so the whole
//! of `GROTZ_REVOKED` is made from this each time.
//!
//! A line is `NAME GENERATION live|revoked [CHANGE]`, where CHANGE is the command whose change may not be on the app yet.
//! Before them are lines `marker NAME [next]`: the markers that the app had when this file was last used with it, and
//! those of the changes that weren't finished. They are in this file so that no copy of it has one without the other. A
//! file from before the markers has none.

use std::collections::{BTreeMap, BTreeSet};
use std::fmt;
use std::str::FromStr;

use grotz_keys::{Generation, Revoked, Tenant};

use crate::plan::Change;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct Entry {
    pub(crate) generation: Generation,
    pub(crate) revoked: bool,
    /// The change that may not be on the app yet.
    pub(crate) unfinished: Option<Change>,
}

/// A secret of the app that says by its name which list `GROTZ_REVOKED` was made from: Fly shows names, not values.
/// Each change sets another one in the same call, with the next number. The random part is there because two copies of
/// the list can both make the same number.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) struct Marker {
    number: u32,
    random: String,
}

pub(crate) type Markers = BTreeSet<Marker>;

impl Marker {
    const PREFIX: &str = "GROTZ_LIST_";

    /// The one after all of these, or `None` if there is no higher number.
    pub(crate) fn after(markers: Markers, random: &str) -> Option<Self> {
        let number = markers.last().map_or(Some(1), |last| last.number.checked_add(1))?;
        Some(Self { number, random: random.to_owned() })
    }

    /// Those among the names of an app's secrets, or the first that looks like one and isn't.
    pub(crate) fn among(names: &[String]) -> Result<Markers, &str> {
        names.iter().filter(|name| name.starts_with(Self::PREFIX)).map(|name| name.parse().map_err(|()| name.as_str())).collect()
    }

    /// Its name without the random part, which a dry run can't know.
    pub(crate) fn pattern(&self) -> String {
        format!("{}{}_<random>", Self::PREFIX, self.number)
    }
}

impl FromStr for Marker {
    type Err = ();

    fn from_str(name: &str) -> Result<Self, ()> {
        let (number, random) = name.strip_prefix(Self::PREFIX).and_then(|rest| rest.split_once('_')).ok_or(())?;
        let marker = Self { number: number.parse().map_err(|_| ())?, random: random.to_owned() };
        let hex = !random.is_empty() && random.bytes().all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b));
        // Only the form that is written: `+1` and `01` are numbers too.
        if hex && marker.to_string() == name { Ok(marker) } else { Err(()) }
    }
}

impl fmt::Display for Marker {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}{}_{}", Self::PREFIX, self.number, self.random)
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct Tenants {
    entries: BTreeMap<Tenant, Entry>,
    /// What the app had when this was last used with it.
    on_app: Markers,
    /// What the changes that aren't finished set there.
    next: Markers,
}

/// How a list and the markers on the app fit.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Fit {
    /// Nothing else has changed the app since.
    Newest,
    /// The app has this marker, which the list doesn't know: tenants were changed with another copy of the list.
    Older(Marker),
    /// The list doesn't know this marker, but has been used with a later one: most likely Fly's answer is old.
    Behind(Marker),
    /// The app lacks every marker that it had.
    Lost,
}

impl Tenants {
    /// `None` if any line isn't as this writes it: one that got lost would let a revoked key work again.
    pub(crate) fn parse(text: &str) -> Option<Self> {
        let mut list = Self::default();
        for line in text.lines() {
            let fields: Vec<&str> = line.split_ascii_whitespace().collect();
            // No tenant has this name: it has no slash.
            if let ["marker", name, next @ ..] = &fields[..] {
                let markers = match next {
                    [] => &mut list.on_app,
                    ["next"] => &mut list.next,
                    _ => return None,
                };
                if !markers.insert(name.parse().ok()?) {
                    return None;
                }
                continue;
            }
            let (&[name, generation, state], change) = fields.split_first_chunk::<3>()?;
            let entry = Entry {
                generation: generation.parse().ok()?,
                revoked: match state {
                    "live" => false,
                    "revoked" => true,
                    _ => return None,
                },
                unfinished: match change {
                    [] => None,
                    [change] => Some(Change::parse(change)?),
                    _ => return None,
                },
            };
            if list.entries.insert(name.parse().ok()?, entry).is_some() {
                return None;
            }
        }
        Some(list)
    }

    pub(crate) fn get(&self, tenant: &Tenant) -> Option<Entry> {
        self.entries.get(tenant).copied()
    }

    pub(crate) fn iter(&self) -> impl Iterator<Item = (&Tenant, &Entry)> {
        self.entries.iter()
    }

    /// The list with this entry instead of the tenant's old one.
    #[must_use]
    pub(crate) fn with(&self, tenant: &Tenant, entry: Entry) -> Self {
        let mut list = self.clone();
        list.entries.insert(tenant.clone(), entry);
        list
    }

    /// The list before a change that sets `marker` on an app that shows the markers `on_app`. Those of earlier changes
    /// that weren't finished stay, as Fly's list can be behind: forgotten, they would pass for another machine's.
    #[must_use]
    pub(crate) fn setting(self, on_app: &Markers, marker: &Marker) -> Self {
        let mut next = self.unseen(on_app);
        next.insert(marker.clone());
        Self { on_app: on_app.clone(), next, ..self }
    }

    /// The markers of changes that weren't finished which aren't among those that the app shows.
    pub(crate) fn unseen(&self, on_app: &Markers) -> Markers {
        &self.next - on_app
    }

    /// Whether nothing is in it. This never writes such a file.
    pub(crate) fn is_empty(&self) -> bool {
        self.entries.is_empty() && self.on_app.is_empty() && self.next.is_empty()
    }

    /// The list once it is on the app, which has these markers. The app always gets the whole of it, so that finishes
    /// every change.
    #[must_use]
    pub(crate) fn finished(&self, on_app: Markers) -> Self {
        let entries = self.entries.iter().map(|(tenant, entry)| (tenant.clone(), Entry { unfinished: None, ..*entry })).collect();
        Self { entries, on_app, next: Markers::new() }
    }

    /// Whether the app may have another list than this: a change isn't finished, or this was merged from two files.
    pub(crate) fn is_unfinished(&self) -> bool {
        !self.next.is_empty()
    }

    /// The markers that the app had when this was last used with it.
    pub(crate) fn on_app(&self) -> &Markers {
        &self.on_app
    }

    /// Whether this is the newest list there is, going by the markers on the app now.
    ///
    /// The marker of the newest list is on the app until a later one is, and a file that knows a marker has what the
    /// list with it had. So knowing every one that is there is enough.
    pub(crate) fn fits(&self, now: &Markers) -> Fit {
        let unknown = now.iter().rev().find(|marker| !self.on_app.contains(marker) && !self.next.contains(marker));
        match unknown {
            Some(unknown) if self.on_app.last().is_some_and(|last| unknown.number < last.number) => Fit::Behind(unknown.clone()),
            Some(unknown) => Fit::Older(unknown.clone()),
            None if now.is_empty() && !self.on_app.is_empty() => Fit::Lost,
            None => Fit::Newest,
        }
    }

    /// What the app must have.
    pub(crate) fn revoked(&self) -> Revoked {
        let mut revoked = Revoked::default();
        for (tenant, entry) in &self.entries {
            revoked.set(tenant.clone(), (!entry.revoked).then_some(entry.generation));
        }
        revoked
    }
}

/// The file's text: the markers, then the tenants in the order of the names' bytes, the same on every machine.
impl fmt::Display for Tenants {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        for marker in &self.on_app {
            writeln!(f, "marker {marker}")?;
        }
        for marker in &self.next {
            writeln!(f, "marker {marker} next")?;
        }
        for (tenant, entry) in &self.entries {
            write!(f, "{tenant} {} {}", entry.generation, if entry.revoked { "revoked" } else { "live" })?;
            if let Some(change) = entry.unfinished {
                write!(f, " {}", change.command())?;
            }
            writeln!(f)?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const TEXT: &str = "Other/x.y_z 0 live\na/b 3 live rotate-key\na/b.c 0 revoked\na/c 2 revoked remove\na/d 1 live add\n";

    fn markers(names: &[&str]) -> Markers {
        names.iter().map(|name| name.parse().unwrap()).collect()
    }

    #[test]
    fn a_file_from_before_the_markers_is_read_and_written_the_same() {
        let tenants = Tenants::parse(TEXT).unwrap();
        assert_eq!(tenants.to_string(), TEXT);
        assert_eq!(tenants.revoked().to_string(), "a/b=3,a/b.c,a/c,a/d=1");
        assert_eq!(Tenants::parse("").unwrap(), Tenants::default());
    }

    #[test]
    fn markers_are_kept_with_the_tenants() {
        let marker = "GROTZ_LIST_8_0c".parse().unwrap();
        let setting = Tenants::parse("a/b 1 live add\n").unwrap().setting(&markers(&["GROTZ_LIST_7_ab"]), &marker);
        assert_eq!(setting.to_string(), "marker GROTZ_LIST_7_ab\nmarker GROTZ_LIST_8_0c next\na/b 1 live add\n");
        assert_eq!(Tenants::parse(&setting.to_string()), Some(setting.clone()));
        assert_eq!(setting.finished(Markers::from([marker])).to_string(), "marker GROTZ_LIST_8_0c\na/b 1 live\n");
    }

    #[test]
    fn a_line_that_is_not_as_it_was_written_spoils_the_list() {
        for bad in [
            "broken",
            "",
            "a/b 0",
            "a/b 0 gone",
            "a/b x live",
            "a/b 01 live",
            "a 0 live",
            "a/b 0 live add more",
            "a/b 0 live what",
            "marker",
            "marker x",
            "marker GROTZ_LIST_1_ab last",
            "marker GROTZ_LIST_1_ab next next",
        ] {
            assert_eq!(Tenants::parse(&format!("{TEXT}{bad}\n")), None, "{bad:?}");
        }
        assert_eq!(Tenants::parse("a/b 0 live\na/b 1 live\n"), None, "twice");
    }

    #[test]
    fn a_list_fits_only_the_app_as_it_left_it() {
        let list = Tenants::parse("marker GROTZ_LIST_1_a\nmarker GROTZ_LIST_2_b next\n").unwrap();
        for newest in [&["GROTZ_LIST_1_a"][..], &["GROTZ_LIST_1_a", "GROTZ_LIST_2_b"], &["GROTZ_LIST_2_b"]] {
            assert_eq!(list.fits(&markers(newest)), Fit::Newest, "{newest:?}");
        }
        // The same number from another copy isn't the same.
        for older in [&["GROTZ_LIST_2_c"][..], &["GROTZ_LIST_1_a", "GROTZ_LIST_2_c"]] {
            assert_eq!(list.fits(&markers(older)), Fit::Older("GROTZ_LIST_2_c".parse().unwrap()), "{older:?}");
        }
        assert_eq!(list.fits(&Markers::new()), Fit::Lost);
        // Fly's answer from before this list was set, or from before the older marker was removed.
        let list = Tenants::parse("marker GROTZ_LIST_2_b\n").unwrap();
        for behind in [&["GROTZ_LIST_1_a"][..], &["GROTZ_LIST_1_a", "GROTZ_LIST_2_b"]] {
            assert_eq!(list.fits(&markers(behind)), Fit::Behind("GROTZ_LIST_1_a".parse().unwrap()), "{behind:?}");
        }
        assert_eq!(Tenants::default().fits(&Markers::new()), Fit::Newest);
    }

    #[test]
    fn names_of_markers() {
        let names = |names: &[&str]| names.iter().map(|n| (*n).to_owned()).collect::<Vec<_>>();
        let good = names(&["GROTZ_KEY", "GROTZ_LIST_10_ab", "GROTZ_LIST_9_ff", "GROTZ_REVOKED"]);
        let found = Marker::among(&good).unwrap();
        assert_eq!(Marker::after(found, "00").unwrap().to_string(), "GROTZ_LIST_11_00", "by number, not by name");
        assert_eq!(Marker::after(Markers::new(), "00").unwrap().to_string(), "GROTZ_LIST_1_00");
        for bad in
            ["GROTZ_LIST_", "GROTZ_LIST_1", "GROTZ_LIST_1_", "GROTZ_LIST_01_a", "GROTZ_LIST_+1_a", "GROTZ_LIST_1_G", "GROTZ_LIST_1_a_b"]
        {
            assert_eq!(Marker::among(&names(&["GROTZ_KEY", bad])), Err(bad));
        }
    }
}
