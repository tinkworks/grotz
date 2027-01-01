use std::collections::BTreeSet;

use grotz_keys::Revoked;
use tear_pbt::prelude::*;

use super::*;
use crate::error::{Error, Result};
use crate::live::{World, take};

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
    let (old, new) = (markers(&["GROTZ_LIST_1_ab"]), "GROTZ_LIST_2_cd".parse::<Marker>().unwrap());
    let both = markers(&["GROTZ_LIST_1_ab", "GROTZ_LIST_2_cd"]);
    let list = |text: &str| Step::WriteTenants(Tenants::parse(text).unwrap());
    assert_eq!(
        plan.steps,
        [
            list("marker GROTZ_LIST_1_ab\nmarker GROTZ_LIST_2_cd next\na/b 2 live rotate-key\nc/d 4 revoked\n"),
            Step::WaitUntilIdle,
            Step::CheckMarkers { expected: old.clone(), when: When::Before },
            Step::SetSecret { name: "GROTZ_REVOKED", value: Secret::new("a/b=2,c/d"), marker: Some(new) },
            Step::CheckMarkers { expected: both, when: When::After },
            Step::RemoveMarkers(old),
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
    assert_eq!(of("a/b 0 revoked\n", Change::Remove, "a/b").unwrap().steps, [] as [Step; 0]);

    let (none, one) = (Markers::new(), markers(&["GROTZ_LIST_1_ab"]));
    let list = |text: &str| Tenants::parse(text);
    assert!(newest(None, false, &none).is_ok());
    assert_eq!(newest(None, true, &none), Err(Refusal::NoFile));
    assert_eq!(newest(None, false, &one), Err(Refusal::NoFile));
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
        }
    }

    /// The generation whose key the app takes now.
    fn works(&self, tenant: &Tenant) -> Option<Generation> {
        self.app.clone().unwrap_or_default().generation(tenant)
    }

    /// What a command here would do now, as `tenant::change` asks for it.
    fn plan(&mut self, change: Change, tenant: &Tenant, now: bool) -> Result<Plan, Refusal> {
        self.made += 1;
        let tenants = newest(self.files[self.here].clone(), self.app.is_some(), &self.markers)?;
        plan(&tenants, change, tenant, &Given { markers: &self.markers, random: &format!("{:x}", self.made), now })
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
            Step::CheckMarkers { expected, .. } if *expected != self.markers => return Err(Error::new("another command")),
            Step::SetSecret { value, marker, .. } => {
                let before = self.names.clone().map(|tenant| (self.works(&tenant), tenant));
                // Malformed, it would keep the proxy from starting.
                self.app = Some(value.expose().parse().expect("the proxy can read the list"));
                self.markers.extend(marker.clone());
                for (worked, tenant) in before {
                    if let Some(worked) = worked
                        && self.works(&tenant) != Some(worked)
                    {
                        self.ended.insert((tenant, worked));
                    }
                }
            }
            Step::RemoveMarkers(old) => self.markers.retain(|marker| !old.contains(marker)),
            Step::WaitUntilIdle | Step::CheckMarkers { .. } | Step::KeepRoot { .. } => {}
        }
        if self.stop == Stop::After(now) { Err(Error::new("after")) } else { Ok(()) }
    }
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
}

fn ops() -> Gen<Vec<Op>> {
    let side = || gens::constant_from(vec![0usize, 1]);
    let stop = gens::frequency([
        (3, gens::constant(Stop::Nowhere)),
        (1, gens::constant_from((0..7).map(Stop::Before).collect::<Vec<_>>())),
        (1, gens::constant_from((0..7).map(Stop::After).collect::<Vec<_>>())),
    ]);
    let change = gens::constant_from(vec![Change::Add, Change::RotateKey, Change::Remove]);
    let change = gens::tuple((change, side(), side(), gens::bool(), stop)).map(|(change, tenant, here, now, stop)| Op::Change {
        change,
        tenant,
        here,
        now,
        stop,
    });
    let op = gens::frequency([(8, change), (2, side().map(|from| Op::Copy { from })), (1, side().map(|at| Op::Lose { at }))]);
    gens::vec(op, 0..=20)
}

/// No sequence of `add`, `rotate-key` and `remove` on two machines, each of which may stop at any step and be tried
/// again or not, with the list file copied in any direction or lost at any time, makes a key work again that once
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

/// Without a lock for all machines, two commands can overlap. In every order of their steps, at most one says that it
/// succeeded; and if the other undid what it did, then that one says that they clashed.
#[test]
fn of_two_commands_that_overlap_one_says_so() {
    const STEPS: u32 = 6;
    let mut undone = 0;
    // Bit by bit, which of the two takes the next step.
    for order in (0u32..1 << (2 * STEPS)).filter(|order| order.count_ones() == STEPS) {
        let mut model = Model::new();
        let tenants = model.names.clone();
        take(&of("", Change::Remove, "x/y").unwrap().steps, &mut model).unwrap();
        model.files[1] = model.files[0].clone();
        let mut left: [Option<Vec<Step>>; 2] = [None, None];
        // What each command stopped at: itself before the first step, or a step.
        let mut stopped: [Option<Option<Step>>; 2] = [None, None];
        for turn in 0..2 * STEPS {
            let who = usize::from(order >> turn & 1 == 1);
            if stopped[who].is_some() {
                continue;
            }
            model.here = who;
            if left[who].is_none() {
                // Looking at the app and writing the file are one turn here.
                let Ok(plan) = model.plan(Change::Remove, &tenants[who], true) else {
                    stopped[who] = Some(None);
                    continue;
                };
                left[who] = Some(plan.steps);
            }
            let step = left[who].as_mut().unwrap().remove(0);
            if model.step(&step).is_err() {
                stopped[who] = Some(Some(step));
            }
        }
        assert!(stopped.iter().any(Option::is_some), "{order:b}: both say that they succeeded");
        for who in [0, 1] {
            let done = stopped[who].is_none();
            assert!(!done || left[who].as_ref().unwrap().is_empty(), "{order:b}: not all steps were taken");
            if done && model.works(&tenants[who]).is_some() {
                undone += 1;
                let clash = matches!(&stopped[1 - who], Some(Some(Step::CheckMarkers { when: When::After, .. })));
                assert!(clash, "{order:b}: {:?}", stopped[1 - who]);
            }
        }
    }
    // It does happen, which is why one command at a time is still the rule.
    assert!(undone > 0);
}
