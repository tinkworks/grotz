// What mek (tinkworks/mek) checks on a pull request to tinkworks/grotz, beside .github/workflows/ci.yml.
// Nothing requires these checks.
//
// Only the functions that need no machine are here: they read the repository through GitHub's API, build nothing
// and run no script. The image's build and its tests need Docker, so they stay in ci.yml.

await Promise.all([
  repoRules(),
  lockRules(),
]);
