//! `grotz tenant` for the tenants that have an app of their own.

use std::fs;
use std::os::unix::fs::PermissionsExt;

use crate::{Fly, KEY, MAIN, Ran};

const ONE: &str = "grotz-exec-one";
const TWO: &str = "grotz-exec-two";
const IMPORT: &str = "secrets import --app grotz-acme";

/// A tenant with two executors, and one with none.
fn tenants(test: &str) -> Fly {
    let fly = Fly::new(test);
    for app in ["grotz-acme", "grotz-solo", ONE, TWO] {
        let config = r#"{"image":"registry/acme:1","env":{}}"#;
        let machine = format!(r#"[{{"id":"m","state":"stopped","private_ip":"fdaa::{app}","config":{config}}}]"#);
        fly.app(app, &machine, r#"[{"name":"executor_data","size_gb":40}]"#);
    }
    let home = fly.home("home");
    home.write("tenants/acme", &format!("app=grotz-acme\nkey={KEY}\nexecutors={ONE},{TWO}\n"));
    home.write("tenants/solo", &format!("app=grotz-solo\nkey={KEY}\nexecutors=\n"));
    fly
}

fn without_paths(ran: &Ran) -> String {
    let word = |word: &str| if word.ends_with("executor.toml") { "FILE".to_owned() } else { word.to_owned() };
    ran.log.lines().map(|line| line.split(' ').map(word).collect::<Vec<_>>().join(" ") + "\n").collect()
}

#[test]
fn a_deploy_gives_the_executors_the_new_image() {
    let fly = tenants("own-deploy");
    let home = fly.home("home");
    let first = home.ok("tenant deploy acme");
    let at = |start: &str| first.log.lines().position(|line| line.starts_with(start)).unwrap();
    assert_eq!(first.calls("deploy --local-only --ha=false --app grotz-acme"), 1, "{first}");
    assert!(at("deploy --local-only") < at("deploy --app grotz-exec-"), "the tenant goes first: {first}");
    let on_new = first.log.lines().filter(|l| l.starts_with("deploy --app grotz-exec-") && l.contains("--image registry/main:1 "));
    assert_eq!(on_new.count(), 2, "{first}");
    assert_eq!(first.calls("apps"), 0, "the count of executors stays: {first}");
    assert!(home.read("tenants/acme").contains(&format!("\nexecutors={ONE},{TWO}\n")));
    assert_eq!(first.calls(IMPORT), 1, "{first}");
    assert!(first.sent(&format!("PRIVATE_ALLOW=fdaa::{ONE},fdaa::{TWO}")) && first.sent(&format!("EXECUTORS={ONE}.flycast,{TWO}.flycast")));
    let toml = fly.get(ONE, "toml");
    for line in [
        "app = \"grotz-exec-one\"",
        "  MAIN_HOST = \"grotz-acme.internal\"",
        "  CACHE_BYTES = \"32212254720\"",
        "  source = \"executor_data\"",
    ] {
        assert!(toml.lines().any(|l| l == line), "{line}: {toml}");
    }

    // Again: the same calls, but for the private link, which is as it was. To set it restarts the machine.
    let again = home.ok("tenant deploy acme");
    let calls = without_paths(&first).replace("registry/main:1", "registry/main:2");
    let calls: String = calls.split_inclusive('\n').filter(|l| !l.starts_with("secrets") && !l.starts_with("  ")).collect();
    assert_eq!(without_paths(&again), calls);

    // It is set when it changed, when it could not be set the last time, and by `executors`.
    fly.change(ONE, "machine", "fdaa::", "fdab::");
    assert_eq!(home.fails("tenant deploy acme", &[("FAKE_FAIL", IMPORT)], "fly failed").calls(IMPORT), 1);
    assert_eq!(home.ok("tenant deploy acme").calls(IMPORT), 1);
    assert_eq!(home.ok("tenant deploy acme").calls(IMPORT), 0);
    assert_eq!(home.ok("tenant executors acme 2").calls(IMPORT), 1);
}

#[test]
fn a_deploy_that_fails_leaves_the_executors_alone() {
    let fly = tenants("own-deploy-fails");
    let ran = fly.home("home").fails("tenant deploy acme", &[("FAKE_FAIL", "deploy --local-only")], "fly failed");
    assert!(!ran.log.contains("grotz-exec") && !ran.err.contains("are not on the new image"), "{ran}");
}

#[test]
fn a_deploy_waits_for_the_tenant() {
    let fly = tenants("own-deploy-busy");
    let home = fly.home("home");
    fly.change("grotz-acme", "machine", "stopped", "started");
    assert_eq!(home.fails("tenant deploy acme", &[], "not idle").calls("deploy"), 0);
    assert!(home.run_with("tenant deploy acme", &[("GROTZ_DEPLOY_NOW", "1")]).ok);
}

#[test]
fn executors_that_fail_are_said_with_the_way_to_finish() {
    let fly = tenants("own-executor-fails");
    let why = "acme was deployed, but its 2 executor(s) are not on the new image; they will not start until you run: grotz tenant executors acme 2";
    let ran = fly.home("home").fails("tenant deploy acme", &[("FAKE_FAIL", &format!("deploy --app {TWO}"))], why);
    assert!(!ran.err.contains(KEY) && !ran.err.contains("grotz-"), "a name or the key is said: {ran}");
}

#[test]
fn without_executors_a_deploy_is_a_wait_and_a_deploy() {
    let fly = tenants("own-solo");
    let ran = fly.home("home").ok("tenant deploy solo");
    assert_eq!((ran.log.lines().count(), ran.calls("machine list --app grotz-solo"), ran.calls("deploy")), (2, 1, 1), "{ran}");
}

#[test]
fn an_unknown_tenant_is_refused() {
    let fly = tenants("own-unknown");
    let home = fly.home("home");
    for command in ["deploy nobody", "show nobody", "rotate-key nobody", "destroy nobody --yes", "executors nobody 1"] {
        assert!(home.fails(&format!("tenant {command}"), &[], "no tenant named nobody").log.is_empty(), "{command}");
    }
    home.fails("tenant show ..", &[], "tenant names are");
}

#[test]
fn the_number_of_executors_can_be_changed() {
    let fly = tenants("own-count");
    let home = fly.home("home");
    home.fails("tenant executors acme 3", &[], "COUNT must be 0 to 2 (GROTZ_MAX_EXECUTORS)");
    let ran = home.ok("tenant executors acme 0");
    assert!(ran.calls("apps destroy grotz-exec-") == 2 && !fly.has(ONE) && !fly.has(TWO), "{ran}");
    assert!(ran.sent("PRIVATE_PORTS=") && ran.out.contains("acme has 0 executor(s)"), "{ran}");
    assert!(home.read("tenants/acme").contains("\nexecutors=\n"));

    let ran = home.ok("tenant executors acme 1");
    let file = home.read("tenants/acme");
    let app = file.lines().find_map(|line| line.strip_prefix("executors=")).unwrap();
    assert!(app.starts_with("grotz-exec-") && ran.sent(&format!("GROTZ_KEY={KEY}")), "{ran}");
    assert!(fly.get(app, "ips").contains("private_v6") && fly.get(app, "volumes").contains("executor_data"), "{ran}");
    assert_eq!(fs::metadata(home.config("tenants/acme")).unwrap().permissions().mode() & 0o777, 0o600);
}

#[test]
fn show_and_rotate_key() {
    let fly = tenants("own-key");
    let home = fly.home("home");
    let ran = home.ok("tenant show acme");
    assert!(ran.out.starts_with("app: grotz-acme\nurl: grpcs://grotz-acme.fly.dev\nbuild:fly --remote_executor="), "{ran}");
    assert!(ran.out.ends_with(&format!("x-grotz-key={KEY}\n")) && ran.log.is_empty(), "{ran}");

    let dry = home.ok("tenant --dry-run rotate-key acme");
    assert!(dry.log.is_empty() && dry.out.contains("fly secrets import --app grotz-acme # GROTZ_KEY=<redacted>"), "{dry}");
    home.fails("tenant rotate-key acme", &[("FAKE_FAIL", &format!("secrets import --app {TWO}"))], "may have a new key that was not kept");
    let ran = home.ok("tenant rotate-key acme");
    let key = ran.out.lines().last().unwrap().split_once("x-grotz-key=").unwrap().1.to_owned();
    assert!(key.len() == 64 && !ran.err.contains(&key), "{ran}");
    assert_eq!(ran.log.matches(&format!("stdin: GROTZ_KEY={key}\n")).count(), 3, "the app and both executors: {ran}");
    assert_eq!(home.ok("tenant show acme").out, ran.out);
}

#[test]
fn a_tenant_is_destroyed_only_with_yes_and_never_the_shared_app() {
    let fly = tenants("own-destroy");
    let home = fly.home("home");
    assert_eq!(home.fails("tenant destroy acme", &[], "for good; add --yes").log, "");
    home.write("tenants/main", &format!("app={MAIN}\nkey={KEY}\nexecutors=\n"));
    assert_eq!(home.fails("tenant destroy main --yes", &[], "is the shared app").log, "");
    // After a failure, the same command goes on with what is left.
    home.fails("tenant destroy acme --yes", &[("FAKE_FAIL", "apps destroy grotz-acme")], "fly failed");
    assert!(!fly.has(ONE) && !fly.has(TWO) && fly.has("grotz-acme"));
    home.ok("tenant destroy acme --yes");
    assert!(!fly.has("grotz-acme") && !home.config("tenants/acme").exists() && fly.has(MAIN));
}

/// `adopt-main` and `adopt-executor` take such apps. A tenant's command would then take the key or the volume from one of
/// the pool's executors.
#[test]
fn an_app_that_is_an_executor_of_the_pool_is_refused() {
    let fly = tenants("own-pool");
    let home = fly.home("home");
    let commands =
        ["rotate-key acme", "destroy acme --yes", "executors acme 0", "deploy acme", "show acme", "--dry-run destroy acme --yes"];
    let refused = |why: &str| {
        for command in commands {
            let ran = home.fails(&format!("tenant {command}"), &[], why);
            assert!(ran.log.is_empty() && !ran.err.contains("grotz-acme"), "{command}: {ran}");
        }
    };
    for app in ["grotz-acme", TWO] {
        home.write("pool", &format!("executors=x,{app}\nmain_before=\nlink=\nkeyed=:\n"));
        refused("is an executor of the pool now");
    }
    home.write("pool", "executors=x\n");
    refused("is not as this wrote it");
    home.write("pool", "executors=x\nmain_before=\nlink=\nkeyed=:\n");
    home.ok("tenant show acme");

    // The same for a tenant of the shared app, if the file with its name is wrong.
    home.write("pool", &format!("executors={MAIN}\nmain_before=\nlink=\nkeyed=:\n"));
    for command in ["init-root", "add a/b", "rotate-key a/b", "remove a/b --yes", "show a/b"] {
        assert!(home.fails(&format!("tenant {command}"), &[], "is an executor of the pool now").log.is_empty(), "{command}");
    }
    home.fails("pool count 1", &[], "has the main app among the executors");
}

#[test]
fn the_pool_and_a_tenant_are_not_changed_at_the_same_time() {
    let fly = tenants("own-lock");
    let home = fly.home("home");
    fs::create_dir(home.config("pool.lock")).unwrap();
    assert_eq!(home.fails("tenant destroy acme --yes", &[], "another grotz is changing").log, "");
}
