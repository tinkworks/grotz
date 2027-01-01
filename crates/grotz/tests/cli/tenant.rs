//! `grotz tenant` for the tenants of the shared app.

use std::fs;
use std::os::unix::fs::PermissionsExt;

use grotz_keys::{Root, Tenant};

use crate::{Fly, Home, MAIN, Ran};

const IMPORT: &str = "secrets import --app grotz-main";
const FAILS: [(&str, &str); 1] = [("FAKE_FAIL", "secrets import")];
/// As flyctl does when it has saved the secrets and can't restart the machine.
const FAILS_AFTER: [(&str, &str); 1] = [("FAKE_HALF", "secrets import")];

/// A machine with a root that is set on the app.
fn ready<'f>(fly: &'f Fly, name: &str) -> Home<'f> {
    let home = fly.home(name);
    home.ok("tenant init-root");
    home
}

/// The key that others derive too.
fn key(home: &Home<'_>, tenant: &str, generation: u32) -> String {
    let tenant: Tenant = tenant.parse().unwrap();
    Root::new(home.read("root").trim_end()).unwrap().key(&tenant, generation.to_string().parse().unwrap()).expose().to_owned()
}

/// What `add`, `rotate-key` and `show` print.
fn lines(home: &Home<'_>, tenant: &str, generation: u32) -> String {
    let key = key(home, tenant, generation);
    format!(
        "tenant: {tenant}\nkey: {key}\nbuild:fly --remote_executor=grpcs://grotz-main.fly.dev\n\
         build:fly --remote_header=x-grotz-tenant={tenant}\nbuild:fly --remote_header=x-grotz-key={key}\n"
    )
}

fn markers(fly: &Fly) -> Vec<String> {
    let secrets = fly.get(MAIN, "secrets");
    secrets.split('"').filter(|word| word.starts_with("GROTZ_LIST_")).map(str::to_owned).collect()
}

/// `GROTZ_REVOKED` was set once, to this, with a marker in the same call, which is the only one on the app now.
fn assert_set(fly: &Fly, ran: &Ran, revoked: &str) {
    let sent: Vec<&str> = ran.log.lines().filter_map(|line| line.strip_prefix("  stdin: ")).collect();
    let [marker] = &markers(fly)[..] else { panic!("not one marker: {ran}") };
    assert_eq!(sent, [format!("GROTZ_REVOKED={revoked}"), format!("{marker}=1")], "{ran}");
    assert_eq!(ran.calls(IMPORT), 1, "{ran}");
}

fn mode(home: &Home<'_>, name: &str) -> u32 {
    fs::metadata(home.config(name)).unwrap().permissions().mode() & 0o777
}

#[test]
fn create_makes_nothing_and_points_to_add() {
    let fly = Fly::new("tenant-create");
    let home = fly.home("home");
    for command in ["tenant create acme", "tenant create o/repo", "tenant create"] {
        assert_eq!(home.fails(command, &[], "add owner/repo").log, "");
    }
}

#[test]
fn the_root_is_made_once_and_kept() {
    let fly = Fly::new("tenant-root");
    let home = fly.home("home");
    home.fails("tenant add o/repo", &[], "no root in");
    assert!(!home.config("revoked").exists());
    // One that the app has and this machine doesn't is not replaced.
    let secrets = fly.get(MAIN, "secrets");
    fly.set(MAIN, "secrets", r#"[{"name":"GROTZ_ROOT"}]"#);
    assert!(!home.fails("tenant init-root", &[], "has a GROTZ_ROOT already").changed() && !home.config("root").exists());
    fly.set(MAIN, "secrets", &secrets);

    let ran = home.ok("tenant init-root");
    let root = home.read("root").trim_end().to_owned();
    assert!(root.len() == 64 && mode(&home, "root") == 0o600);
    assert!(ran.sent(&format!("GROTZ_ROOT={root}")) && ran.log.matches("stdin").count() == 1, "{ran}");
    assert!(!ran.out.contains(&root) && !ran.err.contains(&root) && ran.err.contains("restarts the machine"), "{ran}");
    let ran = home.ok("tenant init-root");
    assert!(ran.sent(&format!("GROTZ_ROOT={root}")) && home.read("root").trim_end() == root, "{ran}");

    fs::set_permissions(home.config("root"), fs::Permissions::from_mode(0o644)).unwrap();
    home.fails("tenant add o/repo", &[], "is open to others");
}

#[test]
fn without_the_apps_name_it_says_where_that_goes() {
    let fly = Fly::new("tenant-no-app");
    let home = fly.home("home");
    let why = "write the name of the Fly app that runs grotz there ('fly apps list' has it)";
    home.write("app", "\n");
    assert_eq!(home.fails("tenant init-root", &[], why).log, "");
    fs::remove_file(home.config("app")).unwrap();
    assert_eq!(home.fails("tenant init-root", &[], why).log, "");
    assert!(!home.config("root").exists());
}

#[test]
fn a_tenant_from_its_first_key_to_its_third() {
    let fly = Fly::new("tenant-life");
    let home = ready(&fly, "home");
    let ran = home.ok("tenant add o/repo");
    assert_eq!(ran.out, lines(&home, "o/repo", 0));
    assert!(ran.err.contains(r#"exec_properties = {"grotz-tenant": "o/repo"}"#), "{ran}");
    // It only looks whether the app has a list that is missing here.
    assert_eq!(ran.log, "secrets list --app grotz-main --json\n");
    assert_eq!((home.ok("tenant show o/repo").out, home.ok("tenant add o/repo").out), (ran.out.clone(), ran.out));
    assert_eq!(mode(&home, "revoked"), 0o600);
    home.ok("tenant add Other/x.y_z");

    let ran = home.ok("tenant rotate-key o/repo");
    assert_eq!(ran.out, lines(&home, "o/repo", 1));
    assert_set(&fly, &ran, "o/repo=1");
    assert_eq!(ran.calls("machine list --app grotz-main"), 1, "it waits: {ran}");
    assert_eq!(home.ok("tenant show o/repo").out, ran.out);

    assert_eq!(home.fails("tenant remove o/repo", &[], "add --yes").log, "");
    let ran = home.ok("tenant remove o/repo --yes");
    assert_set(&fly, &ran, "o/repo");
    assert!(!ran.out.contains(&key(&home, "o/repo", 1)), "{ran}");
    assert_eq!(home.ok("tenant show o/repo").out, "o/repo: revoked\n");
    assert!(!home.fails("tenant rotate-key o/repo", &[], "is revoked; 'grotz tenant add o/repo'").changed());
    assert_eq!(home.ok("tenant list").out, "Other/x.y_z live\no/repo revoked\n");

    // Added again, it gets the next key, never the revoked one. The secret always has the whole list.
    let ran = home.ok("tenant add o/repo");
    assert_eq!(ran.out, lines(&home, "o/repo", 2));
    assert_set(&fly, &ran, "o/repo=2");
    assert_set(&fly, &home.ok("tenant remove Other/x.y_z --yes"), "Other/x.y_z,o/repo=2");
}

/// A removal is set even if this file has it already: Fly's list of markers can be behind.
#[test]
fn a_removal_is_always_set() {
    let fly = Fly::new("tenant-remove-again");
    let home = ready(&fly, "home");
    home.ok("tenant add o/repo");
    home.ok("tenant remove o/repo --yes");
    let ran = home.ok("tenant remove o/repo --yes");
    assert_set(&fly, &ran, "o/repo");
    assert!(ran.out.contains("o/repo is revoked"), "{ran}");
}

/// One machine removes a tenant, and its file is copied to another. Its `add` then stops before it sets anything, and the
/// other removes the tenant once more. If that set nothing, the first machine's next change, for any tenant, would make the
/// new key work.
#[test]
fn a_removal_on_one_machine_ends_an_add_that_stopped_on_another() {
    let fly = Fly::new("tenant-two-homes");
    let (a, b) = (ready(&fly, "a"), fly.home("b"));
    a.ok("tenant add o/repo");
    a.ok("tenant add other/one");
    a.ok("tenant remove o/repo --yes");
    b.write("revoked", &a.read("revoked"));
    a.fails("tenant add o/repo", &FAILS, "NOT live");
    assert_set(&fly, &b.ok("tenant remove o/repo --yes"), "o/repo");
    let list = a.read("revoked");
    for command in ["rotate-key other/one", "add o/repo", "remove other/one --yes"] {
        let ran = a.fails(&format!("tenant {command}"), &[], "is an older copy");
        assert!(!ran.changed() && a.read("revoked") == list, "{command}: {ran}");
    }
}

#[test]
fn a_change_that_could_not_be_set_is_said_and_finished_by_the_same_command() {
    let fly = Fly::new("tenant-finish");
    let home = ready(&fly, "home");
    home.ok("tenant add o/repo");
    let ran = home.fails("tenant rotate-key o/repo", &FAILS, "NOT live");
    assert!(ran.out.is_empty(), "a key that doesn't work: {ran}");
    assert!(ran.err.contains("the old key still works") && ran.err.contains("run 'grotz tenant rotate-key o/repo' again"), "{ran}");
    assert!(!ran.err.contains(MAIN) && !ran.err.contains(home.read("root").trim_end()), "{ran}");
    assert_eq!(home.ok("tenant list").out, "o/repo live (not live yet)\n");
    assert!(home.ok("tenant show o/repo").err.contains("is NOT live yet"));
    let ran = home.ok("tenant rotate-key o/repo");
    assert_eq!(ran.out, lines(&home, "o/repo", 1), "not another one");
    assert_set(&fly, &ran, "o/repo=1");
    assert_eq!(home.ok("tenant list").out, "o/repo live\n");

    // Never idle: nothing is set. GROTZ_DEPLOY_NOW=1 doesn't wait.
    fly.change(MAIN, "machine", "stopped", "started");
    let ran = home.fails("tenant remove o/repo --yes", &[], "NOT live");
    assert!(ran.calls("secrets import") == 0 && ran.err.contains("run 'grotz tenant remove o/repo --yes' again"), "{ran}");
    let ran = home.run_with("tenant remove o/repo --yes", &[("GROTZ_DEPLOY_NOW", "1")]);
    assert!(ran.ok);
    assert_set(&fly, &ran, "o/repo");
    fly.change(MAIN, "machine", "started", "stopped");

    let ran = home.fails("tenant add o/repo", &FAILS, "run 'grotz tenant add o/repo' again");
    assert!(ran.err.contains("If its removal never went through, the old key still works."), "{ran}");
    assert_eq!(home.ok("tenant add o/repo").out, lines(&home, "o/repo", 2));
}

#[test]
fn without_the_list_or_a_look_at_the_app_nothing_is_changed() {
    let fly = Fly::new("tenant-no-list");
    let home = ready(&fly, "home");
    home.ok("tenant add o/repo");
    home.ok("tenant rotate-key o/repo");
    let good = home.read("revoked");
    let commands = ["add new/two", "rotate-key o/repo", "remove o/repo --yes"];
    // The app has a list. Without the file, or with an empty one, a change would forget who was revoked. The marker may be
    // missing too, if the list is from before there were any.
    for without_marker in [false, true] {
        if without_marker {
            fly.set(MAIN, "secrets", r#"[{"name":"GROTZ_REVOKED"}]"#);
        }
        for empty in [false, true] {
            fs::remove_file(home.config("revoked")).unwrap();
            if empty {
                home.write("revoked", "");
            }
            for command in commands {
                let ran = home.fails(&format!("tenant {command}"), &[], "or nothing in it; copy that file here first");
                assert!(!ran.changed() && home.config("revoked").exists() == empty, "{ran}");
            }
            home.write("revoked", if empty { &good } else { "" });
        }
    }
    for command in commands {
        let ran = home.fails(&format!("tenant {command}"), &[("FAKE_FAIL", "secrets list")], "could not be listed");
        assert!(!ran.changed() && home.read("revoked") == good, "{ran}");
    }
    home.write("revoked", &format!("{good}broken\n"));
    for command in commands {
        assert_eq!(home.fails(&format!("tenant {command}"), &[], "is not as this wrote it").log, "");
    }
}

#[test]
fn a_dry_run_changes_nothing_and_shows_no_secret() {
    let fly = Fly::new("tenant-dry");
    let home = ready(&fly, "home");
    home.ok("tenant add o/repo");
    home.ok("tenant rotate-key o/repo");
    let (list, root) = (home.read("revoked"), home.read("root"));
    for command in [
        "init-root",
        "add o/repo",
        "add new/one",
        "rotate-key o/repo",
        "remove o/repo --yes",
        "show o/repo",
        "show new/one",
        "rotate-key new/one",
    ] {
        let ran = home.ok(&format!("tenant --dry-run {command}"));
        assert!(ran.log.is_empty() && home.read("revoked") == list, "{command}: {ran}");
        let said = format!("{}{}", ran.out, ran.err);
        let long = said.split(|c: char| !c.is_ascii_hexdigit()).any(|word| word.len() >= 64);
        assert!(!long && !said.contains(MAIN) && !said.contains(root.trim_end()), "{command}: {ran}");
    }
    let ran = home.ok("tenant --dry-run rotate-key o/repo");
    assert!(ran.out.contains(r"printf 'GROTZ_REVOKED=%s\nGROTZ_LIST_2_<random>=1\n' '<redacted>' | fly secrets import"), "{ran}");
    fs::remove_file(home.config("root")).unwrap();
    assert!(home.ok("tenant --dry-run init-root").out.contains("openssl rand") && !home.config("root").exists());
}

#[test]
fn the_two_kinds_of_tenant_are_told_apart() {
    let fly = Fly::new("tenant-kinds");
    let home = ready(&fly, "home");
    for (command, why) in [
        ("destroy o/repo --yes", "destroy is for a tenant with an app of its own; o/repo is on the shared one"),
        ("executors o/repo 1", "executors is for a tenant with an app of its own"),
        ("deploy o/repo", "deploy is for a tenant with an app of its own"),
        ("add acme", "a tenant is owner/repo"),
        ("remove acme --yes", "a tenant is owner/repo"),
        ("add a/b/c", "a tenant is owner/repo"),
        ("add ../é", "a tenant is owner/repo"),
    ] {
        assert!(home.fails(&format!("tenant {command}"), &[], why).log.is_empty(), "{command}");
    }
}

#[test]
fn an_older_copy_of_the_list_is_refused_and_the_newest_is_not() {
    let fly = Fly::new("tenant-older");
    let home = ready(&fly, "home");
    home.ok("tenant add o/repo");
    home.ok("tenant rotate-key o/repo");
    let older = home.read("revoked");
    home.ok("tenant remove new/one --yes");
    let newest = home.read("revoked");
    // From a change before, and from before there were markers.
    for list in [&*older, "a/b 0 live\no/repo 0 live\n"] {
        home.write("revoked", list);
        for command in ["add new/one", "add o/other", "rotate-key o/repo", "remove o/repo --yes"] {
            let ran = home.fails(&format!("tenant {command}"), &[], "is an older copy");
            assert!(ran.err.contains(&format!("'marker {}'", markers(&fly)[0])), "which one is newer: {ran}");
            assert!(!ran.changed() && home.read("revoked") == list, "{ran}");
        }
    }
    home.write("revoked", &newest);
    home.ok("tenant rotate-key o/repo");
}

#[test]
fn a_list_that_is_set_while_this_waits_is_not_overwritten() {
    let fly = Fly::new("tenant-meanwhile");
    let home = ready(&fly, "home");
    home.ok("tenant add o/repo");
    let ran = home.fails("tenant rotate-key o/repo", &[("FAKE_MEANWHILE", "GROTZ_LIST_1_ab")], "NOT live");
    assert!(ran.calls("machine list") == 1 && ran.calls("secrets import") == 0, "{ran}");
    assert!(ran.err.contains("another machine is changing the app's list: GROTZ_LIST_1_ab"), "{ran}");
}

#[test]
fn two_files_are_made_one_as_the_message_says() {
    let fly = Fly::new("tenant-merge");
    let (a, b) = (ready(&fly, "a"), fly.home("b"));
    a.ok("tenant add a/b");
    a.ok("tenant remove a/b --yes");
    b.write("revoked", "marker GROTZ_LIST_1_aa\na/b 0 live\nc/d 0 revoked remove\n");
    b.fails("tenant remove c/d --yes", &[], "Keep both machines' files");
    b.write("revoked", &format!("marker GROTZ_LIST_1_aa next\nmarker {} next\na/b 0 revoked\nc/d 0 revoked\n", markers(&fly)[0]));
    assert_set(&fly, &b.ok("tenant remove a/b --yes"), "a/b,c/d");
    assert_eq!(b.read("revoked"), format!("marker {}\na/b 0 revoked\nc/d 0 revoked\n", markers(&fly)[0]));
}

#[test]
fn a_list_from_before_the_markers_is_taken_and_said() {
    let fly = Fly::new("tenant-first-marker");
    let home = ready(&fly, "home");
    home.write("revoked", "a/b 0 revoked\no/repo 0 live\n");
    fly.set(MAIN, "secrets", r#"[{"name":"GROTZ_REVOKED"}]"#);
    let ran = home.ok("tenant rotate-key o/repo");
    assert!(ran.err.contains("taken for the newest"), "{ran}");
    assert_set(&fly, &ran, "a/b,o/repo=1");
    assert_eq!(home.read("revoked").matches("marker ").count(), 1);
}

/// The app always gets the whole list, so the next change also sets one that had stopped.
#[test]
fn the_other_tenants_whose_keys_a_change_ends_are_named_first() {
    let fly = Fly::new("tenant-others");
    let home = ready(&fly, "home");
    home.ok("tenant add a/b");
    home.ok("tenant add c/d");
    home.ok("tenant add e/f");
    home.fails("tenant remove c/d --yes", &FAILS, "NOT live");
    home.fails("tenant rotate-key e/f", &FAILS, "this also finishes 'grotz tenant remove c/d --yes'");
    let named = [
        "this also finishes 'grotz tenant remove c/d --yes', which had stopped: its key stops working",
        "this also finishes 'grotz tenant rotate-key e/f', which had stopped: any older key of it stops working",
    ];
    let dry = home.ok("tenant --dry-run rotate-key a/b");
    assert!(named.iter().all(|name| dry.err.contains(name)) && !dry.err.contains("rotate-key a/b"), "{dry}");
    // Said before the change: here it stops before it sets anything.
    let ran = home.fails("tenant rotate-key a/b", &[("FAKE_FAIL", "machine list")], "NOT live");
    assert!(named.iter().all(|name| ran.err.find(name) < ran.err.find("wait-idle") && ran.err.contains(name)), "{ran}");
    let ran = home.ok("tenant rotate-key a/b");
    assert!(named.iter().all(|name| ran.err.contains(name)), "{ran}");
    assert_set(&fly, &ran, "a/b=1,c/d,e/f=1");
    assert!(!home.ok("tenant rotate-key a/b").err.contains("this also finishes"), "all is finished");
}

/// `fly` fails after it has set the list, and its list of secrets doesn't show that yet.
#[test]
fn under_a_lag_nothing_is_said_for_sure_and_no_other_machine_is_blamed() {
    let fly = Fly::new("tenant-lag");
    let home = ready(&fly, "home");
    home.ok("tenant add a/b");
    home.ok("tenant rotate-key a/b");
    fly.set(MAIN, "lag", &fly.get(MAIN, "secrets"));
    for _ in 0..2 {
        let ran = home.fails("tenant rotate-key a/b", &FAILS_AFTER, "is most likely NOT live");
        assert!(ran.err.contains("can be a little behind") && ran.err.contains("If another machine changed tenants"), "{ran}");
    }
    assert_eq!(markers(&fly).len(), 3, "the one before, and one of each try");
    fs::remove_file(fly.file(MAIN, "lag")).unwrap();
    assert_set(&fly, &home.ok("tenant rotate-key a/b"), "a/b=2");

    // Another machine's list that was hidden by the lag is said by the next run.
    fly.set(MAIN, "lag", &fly.get(MAIN, "secrets"));
    home.fails("tenant rotate-key a/b", &FAILS_AFTER, "it is said then");
    fly.change(MAIN, "secrets", "[", r#"[{"name":"GROTZ_LIST_9_ff"},"#);
    fs::remove_file(fly.file(MAIN, "lag")).unwrap();
    home.fails("tenant rotate-key a/b", &[], "Keep both machines' files");
}

/// `fly` fails, and so does the look at what it did.
#[test]
fn what_could_not_be_looked_at_is_said() {
    let fly = Fly::new("tenant-blind");
    let home = ready(&fly, "home");
    home.ok("tenant add a/b");
    let blind = [("FAKE_BLIND", "GROTZ_REVOKED"), FAILS_AFTER[0]];
    let ran = home.fails("tenant rotate-key a/b", &blind, "the change may NOT be live");
    assert!(ran.err.contains("If another machine changed tenants at the same time, that doesn't show yet"), "{ran}");
}
