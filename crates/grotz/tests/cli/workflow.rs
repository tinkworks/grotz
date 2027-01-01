//! What `deploy.yml` must say to the tool.

use std::fs;

use crate::repository;

#[test]
fn the_deploy_workflow_passes_now_on_and_has_the_tool_before_it_changes_anything() {
    let text = fs::read_to_string(repository().join(".github/workflows/deploy.yml")).unwrap();
    let steps: Vec<&str> = text.split("\n      - ").collect();
    let step = |what: &str| steps.iter().position(|step| step.contains(what)).unwrap_or_else(|| panic!("no step with {what}"));
    let build = step("cargo build --locked --profile ci --package grotz");
    let (image, wait, deploy) = (step("--build-only --push"), step("./wait-idle.sh"), step("flyctl deploy --image"));
    let executors = step("target/ci/grotz pool deploy-executors\n");
    let check = step("target/ci/grotz pool deploy-executors --check\n");
    assert!(build < check && check < image && image < wait && wait < deploy && deploy < executors);
    assert!(steps[executors].contains("GROTZ_DEPLOY_NOW: ${{ inputs.now && '1' || '' }}"), "{}", steps[executors]);
    assert!(steps[wait].contains("if: ${{ !inputs.now }}"), "{}", steps[wait]);
    for uses in text.lines().filter_map(|line| line.split_once("uses: ")) {
        let commit = uses.1.split_once('@').and_then(|(_, rest)| rest.split(' ').next()).unwrap();
        assert!(commit.len() == 40 && commit.bytes().all(|b| b.is_ascii_hexdigit()), "not pinned: {}", uses.1);
    }
}
