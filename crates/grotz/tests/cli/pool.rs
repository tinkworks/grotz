//! `grotz pool`.

use std::fs;
use std::os::unix::fs::PermissionsExt;

use crate::{Fly, Home, KEY, MAIN, Ran, repository};

const IMPORT_MAIN: &str = "secrets import --app grotz-main";

/// The executors in the pool's file.
fn executors(home: &Home<'_>) -> Vec<String> {
    let file = home.read("pool");
    let line = file.lines().find_map(|line| line.strip_prefix("executors=")).unwrap();
    line.split(',').filter(|app| !app.is_empty()).map(str::to_owned).collect()
}

fn quiet(ran: &Ran) {
    assert!(![KEY, "grotz-main", "grotz-exec"].iter().any(|name| ran.err.contains(name)), "a name or the key is said: {ran}");
}

fn executor(role: &str) -> String {
    format!(r#"[{{"id":"x","state":"stopped","private_ip":"fdaa::x","config":{{"image":"registry/old:1","env":{{{role}}}}}}}]"#)
}

const IS_EXECUTOR: &str = r#""ROLE":"executor""#;
const IS_MAIN: &str = r#""IDLE_MINUTES":"10""#;

fn volume(name: &str, size: u32) -> String {
    format!(r#"[{{"name":"{name}","size_gb":{size},"state":"created"}},{{"name":"gone","size_gb":1,"state":"pending_destroy"}}]"#)
}

#[test]
fn a_dry_run_reads_and_prints_and_changes_nothing() {
    let fly = Fly::new("pool-dry");
    let home = fly.home("home");
    let ran = home.ok("pool --dry-run count 2");
    assert!(!ran.changed() && !ran.log.lines().any(crate::wakes) && !home.config("pool").exists(), "{ran}");
    assert!(ran.out.contains("fly apps create grotz-exec-") && ran.out.contains("fly volumes create executor_data"), "{ran}");
    assert!(!ran.out.contains(KEY) && ran.out.contains("GROTZ_KEY=<redacted>"), "{ran}");
}

#[test]
fn two_new_executors_and_then_nothing_to_do() {
    let fly = Fly::new("pool-new");
    let home = fly.home("home");
    let ran = home.ok("pool count 2");
    quiet(&ran);
    let [one, two] = &executors(&home)[..] else { panic!("not two: {ran}") };
    let hex = one.strip_prefix("grotz-exec-").unwrap();
    assert!(hex.len() == 12 && hex.bytes().all(|b| b.is_ascii_hexdigit()) && one != two, "{one} {two}");
    let create = ran.log.lines().filter(|l| l.starts_with("volumes create executor_data") && l.contains("--size 40 ")).count();
    assert_eq!(create, 2, "two volumes of 40 GB: {ran}");
    let deployed = |app| ran.log.lines().any(|l| l.starts_with(&format!("deploy --app {app} ")) && l.contains("--image registry/main:0 "));
    assert!(deployed(one) && deployed(two), "both on the main image: {ran}");
    let toml = fly.get(one, "toml");
    assert!(toml.contains("\n  CACHE_BYTES = \"32212254720\"\n"), "the cache of 40 GB is 30 GB: {toml}");
    assert!(toml.contains("\n  MAIN_HOST = \"grotz-main.internal\"\n") && toml.contains(&format!("\napp = \"{one}\"\n")), "{toml}");
    assert!(ran.sent("PRIVATE_PORTS=8980,8981,6379"), "{ran}");
    assert!(ran.sent(&format!("PRIVATE_ALLOW=fdaa::{one},fdaa::{two}")), "the link lets them in: {ran}");
    assert!(ran.sent(&format!("EXECUTORS={one}.flycast,{two}.flycast")), "main knows them: {ran}");
    assert_eq!(ran.log.matches(&format!("stdin: GROTZ_KEY={KEY}\n")).count(), 2, "{ran}");
    for app in [one, two] {
        assert!(fly.get(app, "ips").contains("private_v6") && !fly.get(app, "ips").contains("v4"));
    }
    assert_eq!(fs::metadata(home.config("pool")).unwrap().permissions().mode() & 0o777, 0o600);
    assert!(ran.err.contains("gh secret set FLY_EXECUTORS"), "{ran}");

    // Again: nothing to do, so nothing restarts.
    let ran = home.ok("pool count 2");
    assert_eq!(ran.calls("deploy") + ran.calls("secrets import") + ran.calls("apps create"), 0, "{ran}");
}

#[test]
fn a_new_key_goes_to_every_executor_once() {
    let fly = Fly::new("pool-key");
    let home = fly.home("home");
    home.ok("pool count 2");
    home.write("key", "SECRETKEY2");
    let ran = home.ok("pool count 2");
    assert_eq!((ran.log.matches("stdin: GROTZ_KEY=SECRETKEY2").count(), ran.calls("deploy --app grotz-exec-")), (2, 2), "{ran}");
    assert_eq!(home.ok("pool count 2").calls("deploy"), 0, "a key that arrived isn't sent again");
}

#[test]
fn there_is_a_most() {
    let fly = Fly::new("pool-max");
    let home = fly.home("home");
    home.fails("pool count 5", &[], "N must be 0 to 4 (GROTZ_MAX_EXECUTORS)");
    home.fails("pool count 3", &[("GROTZ_MAX_EXECUTORS", "2")], "N must be 0 to 2 (GROTZ_MAX_EXECUTORS)");
    assert!(!home.run("pool count x").ok && !home.config("pool").exists());
}

#[test]
fn one_goes_only_with_yes_and_when_it_is_seen_to_be_idle() {
    let fly = Fly::new("pool-fewer");
    let home = fly.home("home");
    home.ok("pool count 2");
    let two = executors(&home);
    let ran = home.fails("pool count 1", &[], "with its volume of 40 GB for good; add --yes");
    assert!(!ran.changed(), "{ran}");
    // Nor when the volume is gone already.
    fly.set(&two[1], "volumes", "[]");
    home.fails("pool count 1", &[], "add --yes");
    fly.set(&two[1], "volumes", &volume("executor_data", 40));
    // One at work is waited for: nothing is destroyed while the wait fails.
    let ran = home.fails("pool count 1 --yes", &[("FAKE_FAIL", &format!("machine list --app {}", two[1]))], "run the same command again");
    assert_eq!(ran.calls("apps destroy"), 0, "{ran}");
    fly.change(&two[1], "machine", "stopped", "started");
    assert_eq!(home.fails("pool count 1 --yes", &[], "not idle within 60 minutes").calls("apps destroy"), 0);
    assert_eq!(executors(&home), two);
    // GROTZ_DEPLOY_NOW=1 doesn't wait.
    assert!(home.run_with("pool count 1 --yes", &[("GROTZ_DEPLOY_NOW", "1")]).ok && !fly.has(&two[1]) && fly.has(&two[0]));
    assert_eq!(executors(&home), two[..1]);
}

#[test]
fn an_answer_that_cannot_be_read_is_not_an_empty_one() {
    let fly = Fly::new("pool-unread");
    let home = fly.home("home");
    home.ok("pool count 2");
    let two = executors(&home);
    for file in ["volumes", "machine", "ips"] {
        let good = fly.get(&two[1], file);
        for bad in ["", "{}", "null", "[{}]"] {
            fly.set(&two[1], file, bad);
            let ran = home.run("pool count 2");
            assert!(!ran.ok && !ran.changed(), "{file} {bad:?}: {ran}");
            // The addresses of one that goes don't matter.
            if file != "ips" {
                let ran = home.run("pool count 1 --yes");
                assert!(!ran.ok && ran.calls("apps destroy") == 0, "{file} {bad:?}: {ran}");
            }
        }
        fly.set(&two[1], file, &good);
    }
    assert_eq!(executors(&home), two);
}

#[test]
fn a_file_that_cannot_be_read_is_not_an_empty_pool() {
    let fly = Fly::new("pool-file");
    let home = fly.home("home");
    home.ok("pool count 1");
    let good = home.read("pool");
    for bad in ["", "executors=\n", &good.replace("executors=", "executors=,"), &good[..good.len() / 2]] {
        home.write("pool", bad);
        for command in ["pool count 2", "pool count 0 --yes", "pool deploy", "pool status"] {
            let ran = home.fails(command, &[], "is not as this wrote it");
            assert!(ran.log.is_empty() && home.read("pool") == bad, "{ran}");
        }
    }
}

#[test]
fn an_app_that_is_not_seen_is_not_gone() {
    let fly = Fly::new("pool-unseen");
    let home = fly.home("home");
    home.ok("pool count 2");
    let two = executors(&home);
    fly.hide(MAIN);
    assert!(!home.fails("pool count 1 --yes", &[], "sign in to its account").changed(), "in another account");
    fly.unhide(MAIN);
    fly.hide(&two[1]);
    assert!(!home.fails("pool count 1", &[], "add --yes to forget it").changed());
    assert_eq!(executors(&home), two);
    // With --yes it is forgotten, and said to cost money still.
    let dry = home.ok("pool --dry-run count 1 --yes");
    assert!(dry.err.contains(&format!("would forget {}", two[1])), "{dry}");
    let ran = home.ok("pool count 1 --yes");
    assert!(ran.err.contains(&format!("forgot {}, which isn't among the apps", two[1])) && ran.err.contains("costing money"), "{ran}");
    assert_eq!((ran.calls("apps destroy"), executors(&home)), (0, two[..1].to_vec()), "{ran}");
}

#[test]
fn a_destroy_that_was_done_and_reported_as_failed_is_not_denied() {
    let fly = Fly::new("pool-destroy-half");
    let home = fly.home("home");
    home.ok("pool count 1");
    let fail = format!("apps destroy {}", executors(&home)[0]);
    home.fails("pool count 0 --yes", &[("FAKE_HALF", &fail)], "run the same command again");
    let ran = home.ok("pool count 0 --yes");
    assert!(ran.err.contains("if an earlier run destroyed it, all is done") && !ran.err.contains("not destroyed"), "{ran}");
}

#[test]
fn each_one_that_was_destroyed_is_out_of_the_file_at_once() {
    let fly = Fly::new("pool-destroy-two");
    let home = fly.home("home");
    home.ok("pool count 2");
    let two = executors(&home);
    home.fails("pool count 0 --yes", &[("FAKE_FAIL", &format!("apps destroy {}", two[0]))], "run the same command again");
    assert!(!fly.has(&two[1]) && executors(&home) == two[..1]);
}

#[test]
fn the_link_waits_for_main() {
    let fly = Fly::new("pool-link-busy");
    let home = fly.home("home");
    fly.change(MAIN, "machine", "stopped", "started");
    let ran = home.fails("pool count 1", &[], "not idle within 60 minutes");
    assert_eq!((ran.calls("deploy --app grotz-exec-"), ran.calls(IMPORT_MAIN)), (1, 0), "{ran}");
}

#[test]
fn an_adoption_waits_before_it_changes_anything() {
    let fly = Fly::new("pool-adopt-busy");
    let home = fly.home("home");
    fly.app("old-exec", &executor(IS_EXECUTOR), &volume("old_cache", 100));
    fly.app("simee", &executor(IS_MAIN), &volume("simee_data", 400));
    for (app, command) in [("old-exec", "pool adopt-executor old-exec"), ("simee", "pool adopt-main simee --yes")] {
        fly.change(app, "machine", "stopped", "started");
        let ran = home.fails(command, &[], "not idle within 60 minutes");
        assert!(!ran.changed() && !home.config("pool").exists(), "{ran}");
    }
}

#[test]
fn an_adopted_app_without_its_volume_gets_no_new_one() {
    let fly = Fly::new("pool-adopted-volume");
    let home = fly.home("home");
    fly.app("simee", &executor(IS_MAIN), &volume("simee_data", 400));
    home.ok("pool adopt-main simee --yes");
    fly.set("simee", "volumes", "[]");
    assert!(!home.fails("pool count 1", &[], "an adopted app has no volume").changed());
}

#[test]
fn an_app_with_two_volumes_or_machines_is_refused() {
    let fly = Fly::new("pool-two-of");
    let home = fly.home("home");
    home.ok("pool count 1");
    let one = executors(&home).remove(0);
    for (file, why) in [("volumes", "more than one volume"), ("machine", "more than one machine")] {
        let good = fly.get(&one, file);
        let item = good.trim().strip_prefix('[').unwrap().strip_suffix(']').unwrap();
        fly.set(&one, file, &format!("[{item},{item}]"));
        assert!(!home.fails("pool count 1", &[], why).changed(), "{file}");
        fly.set(&one, file, &good);
    }
}

#[test]
fn a_public_address_that_comes_with_the_deploy_is_taken_away() {
    let fly = Fly::new("pool-public");
    let home = fly.home("home");
    let ran = home.run_with("pool count 1", &[("FAKE_PUBLIC", "2a09::9")]);
    assert!(ran.ok && !fly.get(&executors(&home)[0], "ips").contains("2a09::"), "{ran}");
}

#[test]
fn a_link_that_could_not_be_set_is_set_by_the_next_run() {
    let fly = Fly::new("pool-link");
    let home = fly.home("home");
    home.ok("pool count 2");
    let two = executors(&home);
    home.fails("pool count 1 --yes", &[("FAKE_FAIL", IMPORT_MAIN)], "run the same command again");
    assert_eq!(executors(&home), two[..1]);
    assert!(home.read("pool").contains("\nlink=\n"));
    let ran = home.ok("pool count 1");
    assert_eq!((ran.calls("apps destroy"), ran.calls(IMPORT_MAIN), ran.calls("deploy")), (0, 1, 0), "{ran}");
}

#[test]
fn an_app_that_was_half_made_is_finished_and_not_made_twice() {
    let fly = Fly::new("pool-half");
    let home = fly.home("home");
    home.ok("pool count 1");
    let ran = home.fails("pool count 2", &[("FAKE_FAIL", "volumes create")], "run the same command again");
    quiet(&ran);
    let two = executors(&home);
    assert_eq!(two.len(), 2);
    let ran = home.ok("pool count 2");
    assert_eq!((ran.calls("apps create"), ran.calls("volumes create"), ran.calls("deploy")), (0, 1, 1), "{ran}");
    assert_eq!(executors(&home), two);
}

#[test]
fn deploy_is_main_first_and_then_every_executor() {
    let fly = Fly::new("pool-deploy");
    let home = fly.home("home");
    home.ok("pool count 2");
    let two = executors(&home);
    let ran = home.ok("pool deploy");
    let root = repository().display().to_string();
    let deploy = format!("deploy --local-only --ha=false --app grotz-main --config {root}/fly.toml --yes {root}");
    assert!(ran.log.starts_with(&format!("machine list --app grotz-main --json\n{deploy}\n")), "main first, after a look at it: {ran}");
    let on_new = ran.log.lines().filter(|l| l.starts_with("deploy --app grotz-exec-") && l.contains("--image registry/main:1 "));
    assert_eq!(on_new.count(), 2, "{ran}");
    assert_eq!(ran.calls(IMPORT_MAIN), 0, "the link stays as it is: {ran}");

    let ran = home.fails("pool deploy", &[("FAKE_FAIL", "deploy --local-only")], "fly failed");
    assert!(!ran.log.contains("grotz-exec") && !ran.err.contains("was deployed"), "the executors are left alone: {ran}");

    // One that fails is said out loud, and finishing doesn't deploy main or the first again.
    let fail = format!("deploy --app {}", two[1]);
    let ran = home.fails("pool deploy", &[("FAKE_FAIL", &fail)], "the main app was deployed, but");
    assert!(ran.err.contains("finish with: grotz pool count 2"), "{ran}");
    quiet(&ran);
    let ran = home.ok("pool count 2");
    assert_eq!((ran.calls("deploy"), ran.calls(&fail)), (1, 1), "{ran}");
}

#[test]
fn deploy_waits_for_main_and_works_from_a_copy_of_the_repository_only() {
    let fly = Fly::new("pool-deploy-where");
    let home = fly.home("home");
    fly.change(MAIN, "machine", "stopped", "started");
    assert_eq!(home.fails("pool deploy", &[], "not idle within 60 minutes").calls("deploy"), 0);
    assert!(home.run_with("pool deploy", &[("GROTZ_DEPLOY_NOW", "1")]).ok);
    fly.change(MAIN, "machine", "started", "stopped");
    let elsewhere = fly.0.ancestors().last().unwrap().display().to_string();
    assert_eq!(home.fails("pool deploy", &[("GROTZ_TEST_IN", &elsewhere)], "in a copy of the grotz repository").log, "");
    let below = repository().join("crates/grotz").display().to_string();
    assert!(home.run_with("pool deploy", &[("GROTZ_TEST_IN", &below)]).ok);
}

#[test]
fn an_executor_is_adopted_with_its_volume() {
    let fly = Fly::new("pool-adopt-executor");
    let home = fly.home("home");
    home.ok("pool count 1");
    let one = executors(&home).remove(0);
    fly.app("old-exec", &executor(IS_EXECUTOR), &volume("old_cache", 100));
    fly.app("old-main", &executor(IS_MAIN), &volume("data", 400));
    for (app, why) in
        [("old-main", "is not an executor"), (MAIN, "that is the main app"), ("nobody", "no such app"), ("No!", "name of a Fly app")]
    {
        assert!(!home.fails(&format!("pool adopt-executor {app}"), &[], why).changed(), "{app}");
    }
    let ran = home.ok("pool adopt-executor old-exec");
    assert_eq!(ran.calls("volumes create") + ran.calls("apps create") + ran.calls("apps destroy"), 0, "{ran}");
    let toml = fly.get("old-exec", "toml");
    assert!(toml.contains("  source = \"old_cache\"\n") && toml.contains("  DROP_MAIN_DATA = \"\"\n"), "{toml}");
    assert!(toml.contains(&format!("  CACHE_BYTES = \"{}\"\n", 81u64 << 30)), "the cache of 100 GB is 81 GB: {toml}");
    assert_eq!(executors(&home), [one, "old-exec".to_owned()]);
}

#[test]
fn a_main_app_is_adopted_only_with_yes_and_only_if_it_is_a_grotz() {
    let fly = Fly::new("pool-adopt-main");
    let home = fly.home("home");
    fly.app("simee", &executor(""), &volume("simee_data", 400));
    fly.app("other", &executor(IS_EXECUTOR), &volume("x", 100));
    assert!(!home.fails("pool adopt-main simee --yes", &[], "that app isn't a grotz").changed());
    fly.set("simee", "machine", &executor(IS_MAIN));
    assert!(!home.fails("pool adopt-main simee", &[], "volume of 400 GB are deleted (the volume stays); add --yes").changed());
    assert!(!home.fails("pool adopt-main other --yes", &[], "is an executor already").changed());
    let dry = home.ok("pool --dry-run adopt-main simee --yes");
    assert!(!dry.changed() && dry.out.contains("fly ips release 66.0.0.1"), "{dry}");
    assert!(dry.out.contains("volume simee_data, 400 GB: a cache of 336 GB; its first start deletes"), "{dry}");

    home.fails("pool adopt-main simee --yes", &[("FAKE_FAIL", "deploy --app simee")], "run the same command again");
    assert!(home.read("pool").contains("\nmain_before=simee\n"));
    let ran = home.ok("pool adopt-main simee --yes");
    let toml = fly.get("simee", "toml");
    assert!(toml.contains("  source = \"simee_data\"\n") && toml.contains("  DROP_MAIN_DATA = \"yes\"\n"), "{toml}");
    assert!(toml.contains(&format!("  CACHE_BYTES = \"{}\"\n", 336u64 << 30)), "the cache of 400 GB is 336 GB: {toml}");
    let ips = fly.get("simee", "ips");
    assert!(ips.contains("private_v6") && !ips.contains("66.0.0.1") && !ips.contains("2a09::1"), "{ips}");
    assert!(!fly.get("simee", "secrets").contains("DATABASE_URL"), "it has the database still");
    assert!(ran.sent("EXECUTORS=simee.flycast"), "{ran}");
    home.fails("pool count 0", &[], "with its volume of 400 GB for good; add --yes");

    let ran = home.ok("pool status");
    assert!(!ran.changed(), "{ran}");
    assert!(ran.out.contains("\n1 simee: stopped, main's image, volume simee_data 400 GB, 0 public address(es)\n"), "{ran}");
    assert!(ran.out.ends_with("executors: 1 of at most 4; private link set\n"), "{ran}");

    // The pool is full.
    home.fails("pool adopt-executor other", &[("GROTZ_MAX_EXECUTORS", "1")], "the pool has 1 executors already");
    // What is gone isn't made again, as its data would be.
    fly.hide("simee");
    home.fails("pool count 1", &[], "an adopted app is gone from Fly");
    fly.unhide("simee");

    // Nobody left: the link closes.
    let ran = home.ok("pool count 0 --yes");
    assert!(ran.sent("PRIVATE_PORTS=") && ran.sent("PRIVATE_ALLOW=") && ran.sent("EXECUTORS="), "{ran}");
    assert!(home.read("pool").starts_with("executors=\nmain_before=\n"));
}

/// As the deploy workflow runs it: without the files and the key.
fn in_workflow(fly: &Fly, list: &str, env: &[(&str, &str)]) -> Ran {
    workflow(fly, DEPLOY, list, env)
}

const DEPLOY: &str = "pool deploy-executors";
const CHECK: &str = "pool deploy-executors --check";

fn workflow(fly: &Fly, command: &str, list: &str, env: &[(&str, &str)]) -> Ran {
    let home = Home { fly, dir: fly.0.join("runner") };
    let mut all = vec![("FLY_APP", MAIN), ("FLY_EXECUTORS", list)];
    all.extend(env);
    let ran = home.run_with(command, &all);
    let public = format!("{}{}", ran.out, ran.err);
    assert!(!public.contains("simee") && !public.contains("grotz-"), "the public log shows a name: {ran}");
    assert!(!home.dir.exists(), "it keeps nothing");
    ran
}

#[test]
fn the_workflow_deploys_the_executors_without_files_or_names() {
    let fly = Fly::new("pool-workflow");
    let home = fly.home("home");
    fly.app("simee", &executor(IS_MAIN), &volume("simee_data", 400));
    home.ok("pool count 1");
    home.ok("pool adopt-main simee --yes");
    let list = executors(&home).join(", ");
    fly.change(MAIN, "machine", "registry/main:0", "registry/main:9");
    // The image was built on that machine, so nothing is woken to read its id.
    fs::write(fly.0.join("image-id"), "packages\n").unwrap();
    let ran = in_workflow(&fly, &list, &[]);
    assert!(ran.ok && ran.log.matches("--image registry/main:9 ").count() == 2, "{ran}");
    assert_eq!(ran.calls("secrets") + ran.calls("ssh") + ran.calls("ips") + ran.calls("apps"), 0, "{ran}");
    assert!(fly.get("simee", "toml").contains("  DROP_MAIN_DATA = \"yes\"\n"), "an adopted app forgot what it was");
    let id = "2a51f17e810d117749eaf1779bcbaf022b3aee42c13683d09052873855485653"; // the sha256 of that file
    assert!(fly.get("simee", "toml").contains(&format!("  MAIN_IMAGE_ID = \"{id}\"\n")));

    fly.change(MAIN, "machine", "registry/main:9", "registry/main:10");
    let ran = in_workflow(&fly, "simee", &[("FAKE_FAIL", "deploy --app simee")]);
    assert!(!ran.ok, "{ran}");
    let ran = in_workflow(&fly, "simee", &[("FAKE_IP", "fdaa::other")]);
    assert!(!ran.ok && ran.err.contains("new private address"), "main doesn't let it in: {ran}");
    for (list, why) in
        [("", "must be set"), (",", "not a list"), ("simee,,simee", "not a list"), (MAIN, "not a list"), ("si mee!", "not a list")]
    {
        for command in [DEPLOY, CHECK] {
            let ran = workflow(&fly, command, list, &[]);
            assert!(!ran.ok && ran.err.contains(why) && ran.log.is_empty(), "{command} {list:?}: {ran}");
        }
    }
    // The script took a comma too many.
    let ran = workflow(&fly, CHECK, "simee,,", &[]);
    assert!(ran.ok && ran.log.is_empty(), "{ran}");
    let ran = in_workflow(&fly, ",simee,", &[]);
    assert!(ran.ok && ran.calls("machine list --app simee") == 1, "{ran}");
    fly.app("simee-web", &executor(""), &volume("x", 100));
    let ran = in_workflow(&fly, "simee-web", &[]);
    assert!(!ran.ok && !ran.changed() && ran.err.contains("not an executor"), "{ran}");
}

#[test]
fn the_workflow_waits_for_a_busy_executor_but_not_for_a_failed_one_or_with_now() {
    let fly = Fly::new("pool-workflow-now");
    fly.app("simee", &executor(IS_EXECUTOR), &volume("simee_data", 100));
    fly.change("simee", "machine", "stopped", "started");
    let ran = in_workflow(&fly, "simee", &[]);
    assert!(!ran.ok && ran.calls("deploy") == 0 && ran.err.contains("so nothing was done to that app"), "{ran}");
    fly.change("simee", "machine", "started", "failed");
    let ran = in_workflow(&fly, "simee", &[]);
    assert!(ran.ok && ran.calls("machine list --app simee") < 5, "{ran}");
    fly.set("simee", "machine", &executor(IS_EXECUTOR));
    fly.change("simee", "machine", "stopped", "started");
    let ran = in_workflow(&fly, "simee", &[("GROTZ_DEPLOY_NOW", "1")]);
    assert!(ran.ok && ran.calls("deploy --app simee") == 1, "{ran}");
}

#[test]
fn one_command_at_a_time_changes_the_pool() {
    let fly = Fly::new("pool-lock");
    let home = fly.home("home");
    fs::create_dir(home.config("pool.lock")).unwrap();
    assert_eq!(home.fails("pool count 1", &[], "another grotz is changing").log, "");
    home.ok("pool status");
    home.ok("pool --dry-run count 1");
}
