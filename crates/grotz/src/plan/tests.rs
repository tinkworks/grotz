use std::collections::{BTreeMap, BTreeSet};

use grotz_keys::Revoked;
use tear_pbt::prelude::*;

use super::*;
use crate::error::{Error, Result};
use crate::live::{World, take, take_one};

fn markers(names: &[&str]) -> Markers {
    names.iter().map(|name| name.parse().unwrap()).collect()
}

fn of(text: &str, change: Change, tenant: &str) -> Result<Plan, Refusal> {
    let tenants = Tenants::parse(text).unwrap();
    plan(&tenants, change, &tenant.parse().unwrap(), &Given { markers: tenants.on_app(), random: "cd", now: false })
}

fn lists(plan: &Plan) -> Vec<String> {
    plan.steps.iter().filter_map(|s| if let Step::WriteTenants(list) = s { Some(list.to_string()) } else { None }).collect()
}

fn secrets(plan: &Plan) -> Vec<&str> {
    plan.steps.iter().filter_map(|s| if let Step::SetSecret { value, .. } = s { Some(value.expose()) } else { None }).collect()
}

#[test]
fn a_new_tenant_needs_nothing_on_the_app() {
    let new = of("marker GROTZ_LIST_1_ab\n", Change::Add, "a/b").unwrap();
    assert_eq!((lists(&new), secrets(&new)), (vec!["marker GROTZ_LIST_1_ab\na/b 0 live\n".to_owned()], vec![]));
    assert_eq!(of("a/b 2 live\n", Change::Add, "a/b").unwrap().steps, [] as [Step; 0]);
}

#[test]
fn the_list_has_a_change_before_the_app_does_and_forgets_the_old_marker_last() {
    let plan = of("marker GROTZ_LIST_1_ab\na/b 1 live\nc/d 4 revoked\n", Change::RotateKey, "a/b").unwrap();
    let old = markers(&["GROTZ_LIST_1_ab"]);
    let new = NewMarker { marker: "GROTZ_LIST_2_cd".parse().unwrap(), beside: old.clone(), earlier: Markers::new() };
    let list = |text: &str| Step::WriteTenants(Tenants::parse(text).unwrap());
    assert_eq!(
        plan.steps,
        [
            list("marker GROTZ_LIST_1_ab\nmarker GROTZ_LIST_2_cd next\na/b 2 live rotate-key\nc/d 4 revoked\n"),
            Step::WaitUntilIdle,
            Step::CheckBefore(new.clone()),
            Step::SetSecret { name: "GROTZ_REVOKED", value: Secret::new("a/b=2,c/d"), marker: Some(new.clone()) },
            Step::CheckAfter(new),
            list("marker GROTZ_LIST_1_ab\nmarker GROTZ_LIST_2_cd\na/b 2 live\nc/d 4 revoked\n"),
            Step::RemoveMarkers { old, late: Markers::new() },
            list("marker GROTZ_LIST_2_cd\na/b 2 live\nc/d 4 revoked\n"),
        ]
    );
}

#[test]
fn a_change_that_is_not_finished_is_finished_with_its_generation() {
    for (text, change) in
        [("a/b 2 live rotate-key\n", Change::RotateKey), ("a/b 2 live rotate-key\n", Change::Add), ("a/b 2 live add\n", Change::Add)]
    {
        assert_eq!(secrets(&of(text, change, "a/b").unwrap()), ["a/b=2"], "{text:?} {change:?}");
    }
    // A rotation after an `add` that isn't finished is another change.
    assert_eq!(secrets(&of("a/b 2 live add\n", Change::RotateKey, "a/b").unwrap()), ["a/b=3"]);
}

#[test]
fn what_is_refused() {
    assert_eq!(of("", Change::RotateKey, "a/b"), Err(Refusal::NotATenant));
    assert_eq!(of("a/b 0 revoked\n", Change::RotateKey, "a/b"), Err(Refusal::IsRevoked));
    assert_eq!(of("a/b 2147483647 live\n", Change::RotateKey, "a/b"), Err(Refusal::TooMany));
    // Who isn't in the list is revoked all the same: its first key would work.
    assert_eq!(secrets(&of("", Change::Remove, "a/b").unwrap()), ["a/b"]);
    // Who is revoked here already is revoked again: another machine may have added it since.
    assert_eq!(secrets(&of("a/b 0 revoked\n", Change::Remove, "a/b").unwrap()), ["a/b"]);

    let (none, one) = (Markers::new(), markers(&["GROTZ_LIST_1_ab"]));
    let list = |text: &str| Tenants::parse(text);
    assert!(newest(None, false, &none).is_ok());
    assert_eq!(newest(None, true, &none), Err(Refusal::NoFile));
    assert_eq!(newest(None, false, &one), Err(Refusal::NoFile));
    assert_eq!(newest(list(""), true, &none), Err(Refusal::NoFile), "an empty file");
    assert_eq!(newest(list(""), false, &none), Ok(Tenants::default()));
    assert!(newest(list("a/b 0 revoked\n"), true, &none).is_ok(), "the first change with markers");
    assert!(matches!(newest(list("a/b 0 revoked\n"), true, &one), Err(Refusal::OlderCopy(_))));
    assert_eq!(newest(list("marker GROTZ_LIST_1_ab\n"), true, &none), Err(Refusal::MarkerLost));
}

#[test]
fn a_plan_shows_no_secret() {
    let steps = [
        Step::KeepRoot { file: "/a b/root".into(), root: Secret::new("sekrit") },
        Step::SetSecret { name: "GROTZ_ROOT", value: Secret::new("sekrit"), marker: None },
    ];
    let shown = format!("{steps:?} {:?}", steps.each_ref().map(Step::shown));
    assert!(!shown.contains("sekrit") && shown.contains("'/a b/root'"), "{shown}");
}

/// Where a command stops.
#[derive(Clone, Copy, Debug, PartialEq)]
enum Stop {
    Nowhere,
    /// Before the step with this number.
    Before(usize),
    /// After it, though it was done: `fly` said that it failed, or the machine here was turned off.
    After(usize),
}

/// The app, and the list file on each of two machines, as they are after each step.
struct Model {
    files: [Option<Tenants>; 2],
    /// `None`: never set.
    app: Option<Revoked>,
    markers: Markers,
    /// The machine that the command runs on.
    here: usize,
    stop: Stop,
    taken: usize,
    made: u32,
    /// The keys that the app once took and then didn't.
    ended: BTreeSet<(Tenant, Generation)>,
    names: [Tenant; 2],
    /// What Fly lists instead of the markers that are there, for so many looks.
    lag: Option<(Markers, usize)>,
}

impl Model {
    fn new() -> Self {
        let names = ["a/b", "a/b.c"].map(|name| name.parse().unwrap());
        Self {
            files: [Some(Tenants::default()), None],
            app: None,
            markers: Markers::new(),
            here: 0,
            stop: Stop::Nowhere,
            taken: 0,
            made: 0,
            ended: BTreeSet::new(),
            names,
            lag: None,
        }
    }

    /// The markers as Fly lists them now.
    fn listed(&self) -> Markers {
        self.lag.as_ref().map_or_else(|| self.markers.clone(), |(old, _)| old.clone())
    }

    /// The generation whose key the app takes now.
    fn works(&self, tenant: &Tenant) -> Option<Generation> {
        self.app.clone().unwrap_or_default().generation(tenant)
    }

    /// What a command here would do now, as `tenant::change` asks for it.
    fn plan(&mut self, change: Change, tenant: &Tenant, now: bool) -> Result<Plan, Refusal> {
        self.made += 1;
        let markers = self.listed();
        let tenants = newest(self.files[self.here].clone(), self.app.is_some(), &markers)?;
        plan(&tenants, change, tenant, &Given { markers: &markers, random: &format!("{:x}", self.made), now })
    }
}

impl World for Model {
    fn step(&mut self, step: &Step) -> Result<()> {
        let now = self.taken;
        self.taken += 1;
        if self.stop == Stop::Before(now) {
            return Err(Error::new("before"));
        }
        match step {
            Step::WriteTenants(list) => self.files[self.here] = Some(Tenants::parse(&list.to_string()).expect("it can be read back")),
            Step::SetSecret { value, marker, .. } => {
                let before = self.names.clone().map(|tenant| (self.works(&tenant), tenant));
                // Malformed, it would keep the proxy from starting.
                self.app = Some(value.expose().parse().expect("the proxy can read the list"));
                self.markers.extend(marker.iter().map(|new| new.marker.clone()));
                for (worked, tenant) in before {
                    if let Some(worked) = worked
                        && self.works(&tenant) != Some(worked)
                    {
                        self.ended.insert((tenant, worked));
                    }
                }
            }
            Step::RemoveMarkers { old, .. } => self.markers.retain(|marker| !old.contains(marker)),
            Step::WaitUntilIdle | Step::CheckBefore(_) | Step::CheckAfter(_) | Step::KeepRoot { .. } => {}
        }
        if self.stop == Stop::After(now) { Err(Error::new("after")) } else { Ok(()) }
    }

    fn markers(&mut self) -> Result<Markers> {
        let now = self.taken;
        self.taken += 1;
        if matches!(self.stop, Stop::Before(at) | Stop::After(at) if at == now) {
            Err(Error::new("check"))
        } else {
            let listed = self.listed();
            self.lag = self.lag.take().filter(|(_, looks)| *looks > 1).map(|(old, looks)| (old, looks - 1));
            Ok(listed)
        }
    }
}

/// `fly` fails after it has set the list, and Fly's list of secrets is behind for so many looks. The command is run until
/// it says that it is done, and another one after it: neither ever takes this machine's own markers for another's.
#[test]
fn a_marker_that_shows_late_is_no_other_machines() {
    for looks in 2..=8 {
        for start in ["a/b 0 live\n", "marker GROTZ_LIST_1_ab\na/b 0 live\n"] {
            let mut model = Model::new();
            model.files[0] = Tenants::parse(start);
            model.markers = model.files[0].as_ref().unwrap().on_app().clone();
            model.lag = Some((model.markers.clone(), looks));
            let tenant: Tenant = "a/b".parse().unwrap();
            let first = model.plan(Change::RotateKey, &tenant, true).unwrap();
            let set = first.steps.iter().position(|step| matches!(step, Step::SetSecret { .. })).unwrap();
            model.stop = Stop::After(set);
            assert_eq!(take(&first.steps, &mut model).unwrap_err().seen, Some(Seen::NotSet), "{start:?} {looks}");
            model.stop = Stop::Nowhere;
            for change in [Change::RotateKey, Change::Remove] {
                let plan = loop {
                    let plan = model.plan(change, &tenant, true).unwrap_or_else(|refusal| panic!("{start:?} {looks}: {refusal:?}"));
                    match take(&plan.steps, &mut model) {
                        Ok(()) => break plan,
                        Err(at) => assert_eq!(at.seen, Some(Seen::NotSet), "{start:?} {looks} {change:?}: {at:?}"),
                    }
                };
                assert_eq!(model.works(&tenant), plan.generation);
                assert_eq!(model.markers.len(), 1, "no marker is left behind");
                assert_eq!(model.files[0].as_ref().unwrap().on_app(), &model.markers);
            }
        }
    }
}

/// The app always gets the whole list, so a change also finishes those of others that had stopped.
#[test]
fn a_change_names_the_others_that_it_finishes() {
    let text = "a/b 0 live\nc/d 1 revoked remove\ne/f 2 live rotate-key\ng/h 3 live add\ni/j 4 revoked\n";
    let others = [("c/d", Change::Remove), ("e/f", Change::RotateKey), ("g/h", Change::Add)];
    let others = others.map(|(tenant, change)| (tenant.parse().unwrap(), change));
    assert_eq!(of(text, Change::RotateKey, "a/b").unwrap().others, others);
    assert_eq!(of(text, Change::Remove, "c/d").unwrap().others, others[1..], "but not its own");
    assert_eq!(of(text, Change::Add, "k/l").unwrap().others, [], "the first key sets nothing");
}

/// One file of two, made as `tenant::merge` tells a person to.
fn merged(files: [&Tenants; 2]) -> Tenants {
    let texts = files.map(Tenants::to_string);
    let mut markers = BTreeSet::new();
    let mut tenants: BTreeMap<&str, (u32, bool)> = BTreeMap::new();
    for line in texts.iter().flat_map(|text| text.lines()) {
        let words: Vec<&str> = line.split(' ').collect();
        if words[0] == "marker" {
            markers.insert(format!("marker {} next\n", words[1]));
        } else {
            let tenant = tenants.entry(words[0]).or_default();
            *tenant = (tenant.0.max(words[1].parse().unwrap()), tenant.1 || words[2] == "revoked");
        }
    }
    let tenants =
        tenants.iter().map(|(name, (number, revoked))| format!("{name} {number} {}\n", if *revoked { "revoked" } else { "live" }));
    Tenants::parse(&markers.into_iter().chain(tenants).collect::<String>()).unwrap()
}

#[derive(Clone, Copy, Debug)]
enum Op {
    Change {
        change: Change,
        tenant: usize,
        here: usize,
        now: bool,
        stop: Stop,
    },
    /// The list file of one machine is copied to the other, over what is there.
    Copy {
        from: usize,
    },
    Lose {
        at: usize,
    },
    /// One machine gets one file made of both.
    Merge {
        at: usize,
    },
}

fn ops() -> Gen<Vec<Op>> {
    let side = || gens::constant_from(vec![0usize, 1]);
    let stop = gens::frequency([
        (3, gens::constant(Stop::Nowhere)),
        (1, gens::constant_from((0..9).map(Stop::Before).collect::<Vec<_>>())),
        (1, gens::constant_from((0..9).map(Stop::After).collect::<Vec<_>>())),
    ]);
    let change = gens::constant_from(vec![Change::Add, Change::RotateKey, Change::Remove]);
    let change = gens::tuple((change, side(), side(), gens::bool(), stop)).map(|(change, tenant, here, now, stop)| Op::Change {
        change,
        tenant,
        here,
        now,
        stop,
    });
    let op = gens::frequency([
        (8, change),
        (2, side().map(|from| Op::Copy { from })),
        (1, side().map(|at| Op::Lose { at })),
        (1, side().map(|at| Op::Merge { at })),
    ]);
    gens::vec(op, 0..=20)
}

/// No sequence of `add`, `rotate-key` and `remove` on two machines, each of which may stop at any step and be tried
/// again or not, with the list file copied in any direction, merged or lost at any time, makes a key work again that once
/// stopped working. And whoever is told that a key works or is revoked is told the truth. One command runs at a time.
#[test]
fn a_revoked_key_never_works_again() {
    property(ops(), |cx, ops: Vec<Op>| {
        let mut model = Model::new();
        let (mut stopped, mut older) = (false, false);
        for op in ops {
            let (change, tenant, now, stop) = match op {
                Op::Change { change, tenant, here, now, stop } => {
                    model.here = here;
                    (change, model.names[tenant].clone(), now, stop)
                }
                Op::Copy { from } => {
                    model.files[1 - from] = model.files[from].clone();
                    continue;
                }
                Op::Lose { at } => {
                    model.files[at] = None;
                    continue;
                }
                Op::Merge { at } => {
                    if let [Some(one), Some(other)] = &model.files {
                        model.files[at] = Some(merged([one, other]));
                    }
                    continue;
                }
            };
            let plan = match model.plan(change, &tenant, now) {
                Ok(plan) => plan,
                Err(refusal) => {
                    older |= matches!(refusal, Refusal::OlderCopy(_));
                    continue;
                }
            };
            (model.stop, model.taken) = (stop, 0);
            let done = take(&plan.steps, &mut model).is_ok();
            stopped |= !done;
            for (tenant, generation) in &model.ended {
                prop_assert!(model.works(tenant) != Some(*generation), "generation {generation} of {tenant} works again");
            }
            if done {
                prop_assert_eq!(model.works(&tenant), plan.generation);
                prop_assert_eq!(plan.generation.is_none(), change == Change::Remove);
            }
        }
        if stopped && !model.ended.is_empty() {
            cx.collect("stopped, and a key ended");
        }
        if older && !model.ended.is_empty() {
            cx.collect("an older copy was refused, and a key ended");
        }
    })
    .cover("stopped, and a key ended", 20.0)
    .cover("an older copy was refused, and a key ended", 5.0)
    .runs(10_000)
    .seed(97)
    .failure_dir("none")
    .check();
}

/// Without a lock for all machines, two commands can overlap. In every order of their steps, and whether or not either
/// `fly` fails after it has set its list, at most one says that it succeeded; and if the other undid what it did, then
/// that one says that they clashed. One file made of both, as the message tells, then has every revocation of both,
/// and so has the app after the command that the message names.
#[test]
fn of_two_commands_that_overlap_one_says_so_and_merging_keeps_every_revocation() {
    const STEPS: u32 = 7;
    let mut undone = 0;
    let commands = [
        [(Change::Remove, 0), (Change::Remove, 1)],
        [(Change::Remove, 0), (Change::RotateKey, 0)],
        [(Change::Remove, 0), (Change::RotateKey, 1)],
    ];
    for commands in commands {
        for fails in [[false, false], [true, false], [false, true], [true, true]] {
            // Bit by bit, which of the two takes the next step.
            for order in (0u32..1 << (2 * STEPS)).filter(|order| order.count_ones() == STEPS) {
                undone += overlap(commands, fails, order, STEPS);
            }
        }
    }
    // It does happen, which is why one command at a time is still the rule.
    assert!(undone > 0);
}

/// How many of the two commands said that they succeeded and were undone.
fn overlap(commands: [(Change, usize); 2], fails: [bool; 2], order: u32, turns: u32) -> u32 {
    let what = format!("{commands:?} {fails:?} {order:b}");
    let mut model = Model::new();
    let tenants = commands.map(|(_, tenant)| model.names[tenant].clone());
    model.files[0] = Tenants::parse("a/b 0 live\na/b.c 0 live\n");
    let start = model.plan(Change::Remove, &"x/y".parse().unwrap(), true).unwrap();
    take(&start.steps, &mut model).unwrap();
    model.files[1] = model.files[0].clone();

    let mut plans: [Option<Plan>; 2] = [None, None];
    let mut at = [0; 2];
    // Whether each command stopped, and if so what the app showed.
    let mut stopped: [Option<Option<Seen>>; 2] = [None, None];
    for turn in 0..2 * turns {
        let who = usize::from(order >> turn & 1 == 1);
        if stopped[who].is_some() {
            continue;
        }
        model.here = who;
        if plans[who].is_none() {
            // Looking at the app and writing the file are one turn here.
            plans[who] = model.plan(commands[who].0, &tenants[who], true).ok();
        }
        let Some(plan) = &plans[who] else {
            stopped[who] = Some(None);
            continue;
        };
        let Some(step) = plan.steps.get(at[who]) else { continue };
        at[who] += 1;
        model.taken = 0;
        model.stop = if fails[who] && matches!(step, Step::SetSecret { .. }) { Stop::After(0) } else { Stop::Nowhere };
        stopped[who] = take_one(step, &mut model).err().map(|stopped| stopped.seen);
    }
    model.stop = Stop::Nowhere;

    assert!(stopped.iter().any(Option::is_some), "{what}: both say that they succeeded");
    let mut undone = 0;
    for who in [0, 1] {
        if stopped[who].is_some() {
            continue;
        }
        let plan = plans[who].as_ref().unwrap();
        assert_eq!(at[who], plan.steps.len(), "{what}: not all steps were taken");
        if model.works(&tenants[who]) != plan.generation {
            undone += 1;
            assert_eq!(stopped[1 - who], Some(Some(Seen::Clash)), "{what}");
        }
    }

    // What both files say is revoked, finished or not, and the generations they gave up.
    let files = model.files.each_ref().map(|file| file.as_ref().unwrap());
    let revoked: Vec<Tenant> = files.iter().flat_map(|f| f.iter().filter(|(_, e)| e.revoked).map(|(t, _)| t.clone())).collect();
    let numbers: Vec<(Tenant, Generation)> = files.iter().flat_map(|f| f.iter().map(|(t, e)| (t.clone(), e.generation))).collect();
    if plans[0].is_some() {
        assert!(revoked.contains(&tenants[0]), "{what}: this machine's own remove");
    }
    for here in [0, 1] {
        let mut model =
            Model { files: [Some(merged(files)), None], markers: model.markers.clone(), app: model.app.clone(), ..Model::new() };
        model.made = 10 + u32::try_from(here).unwrap();
        // `x/y` is revoked in it, and `a/b.c` may be live: either command sets the list.
        let (change, tenant) =
            if here == 0 || revoked.contains(&model.names[1]) { (Change::Remove, "x/y") } else { (Change::Add, "a/b.c") };
        let plan = model.plan(change, &tenant.parse().unwrap(), true).unwrap_or_else(|refusal| panic!("{what}: {refusal:?}"));
        assert!(take(&plan.steps, &mut model).is_ok(), "{what}");
        assert!(!model.files[0].as_ref().unwrap().is_unfinished() && model.markers.len() == 1, "{what}");
        for tenant in &revoked {
            assert_eq!(model.works(tenant), None, "{what}: {tenant}");
        }
        for (tenant, generation) in &numbers {
            assert!(model.works(tenant).is_none_or(|works| works >= *generation), "{what}: {tenant}");
        }
    }
    undone
}
