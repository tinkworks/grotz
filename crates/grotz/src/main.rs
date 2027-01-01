//! Runs grotz from the owner's machine: its tenants and their keys (README, "One for each tenant"), its executors and
//! deploys ("A second machine").
//!
//! A command for a tenant of the shared app looks at what there is, plans its change as data (`plan`), and then takes the
//! steps one at a time (`live`). `--dry-run` prints them instead. The commands for apps (`pool`, `own`) choose each step
//! from what Fly shows at that moment (`apps`).

mod answers;
mod apps;
mod error;
mod files;
mod fly;
mod idle;
mod live;
mod own;
mod plan;
mod pool;
mod secret;
mod settings;
mod tenant;
mod tenants;

use std::io::{self, Write as _};
use std::process::ExitCode;

use clap::{Args, Parser, Subcommand};

use crate::error::{Error, Result};
use crate::settings::Settings;

#[derive(Parser)]
#[command(name = "grotz", version, about)]
struct Cli {
    #[command(subcommand)]
    command: Command,
}

#[derive(Subcommand)]
enum Command {
    /// Tenants of the shared app: each is a repository with a key of its own
    Tenant {
        /// Print the commands, with names and secrets blotted out, and change nothing
        #[arg(long, global = true)]
        dry_run: bool,
        #[command(subcommand)]
        command: TenantCommand,
    },
    /// The executor machines beside the shared app, for all tenants, and deploys of it
    Pool {
        /// Read from Fly, print what would change something, with the apps' names, and change nothing
        #[arg(long, global = true)]
        dry_run: bool,
        #[command(subcommand)]
        command: PoolCommand,
    },
}

#[derive(Subcommand)]
enum PoolCommand {
    /// Show each executor's machine, image, volume and public addresses
    Status,
    /// Make or remove executors until there are N
    Count {
        #[arg(value_name = "N")]
        count: usize,
        /// Needed for fewer: the last ones are destroyed with their volumes
        #[arg(long)]
        yes: bool,
    },
    /// Deploy the shared app from this copy of the repository, then every executor on its image
    Deploy,
    /// Take in an app that is an executor already, with its volume
    AdoptExecutor { app: String },
    /// Make an app that was a grotz of its own an executor, on its volume
    AdoptMain {
        app: String,
        /// Needed: its public addresses go, and its cache and results are deleted
        #[arg(long)]
        yes: bool,
    },
    /// For deploy.yml: deploy the executors in `FLY_EXECUTORS` on the image of `FLY_APP`
    DeployExecutors {
        /// Only look whether the two are right
        #[arg(long)]
        check: bool,
    },
}

#[derive(Args)]
struct Name {
    /// The repository, owner/repo
    #[arg(value_name = "OWNER/REPO")]
    tenant: String,
}

#[derive(Args)]
struct OwnName {
    /// The tenant's name, without a slash
    #[arg(value_name = "TENANT")]
    tenant: String,
}

#[derive(Subcommand)]
enum TenantCommand {
    /// Make the root secret, if there is none, and set it on the app
    InitRoot,
    /// Print a tenant's key, and a new one if it was removed
    Add(Name),
    /// Give a tenant a new key; the old one stops working
    RotateKey(Name),
    /// Revoke a tenant's key
    Remove {
        #[command(flatten)]
        name: Name,
        /// Needed: whoever uses the key is shut out
        #[arg(long)]
        yes: bool,
    },
    /// Print a tenant's key and its lines for user.bazelrc
    Show(Name),
    /// List the tenants and whether they are revoked
    List,
    /// Remove a tenant that has an app of its own, with its volume and its executors
    Destroy {
        #[command(flatten)]
        name: OwnName,
        /// Needed: nothing of it can be brought back
        #[arg(long)]
        yes: bool,
    },
    /// Give a tenant that has an app of its own COUNT executors; fewer destroys the last ones with their volumes
    Executors {
        #[command(flatten)]
        name: OwnName,
        count: usize,
        /// Forget one that is to go and isn't among the apps that `fly` sees
        #[arg(long)]
        yes: bool,
    },
    /// Deploy the app of a tenant that has one from this copy of the repository, then its executors
    Deploy(OwnName),
    // For who still types it: where it went.
    #[command(hide = true)]
    Create(Rest),
}

#[derive(Args)]
struct Rest {
    #[arg(trailing_var_arg = true, allow_hyphen_values = true)]
    rest: Vec<String>,
}

/// To stdout, where keys may go. Without a panic if nobody reads it.
fn say(text: &str) -> Result<()> {
    io::stdout().write_all(text.as_bytes()).map_err(|e| Error::new(format!("the answer can't be printed: {e}")))
}

fn main() -> ExitCode {
    match run(Cli::parse()) {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            eprintln!("{error}");
            ExitCode::FAILURE
        }
    }
}

fn run(cli: Cli) -> Result<()> {
    match cli.command {
        Command::Tenant { dry_run, command } => run_tenant(dry_run, command),
        Command::Pool { dry_run, command } => run_pool(dry_run, command),
    }
}

fn run_tenant(dry: bool, command: TenantCommand) -> Result<()> {
    let settings = Settings::from_env;
    let on = |name: &str, what| {
        let tenant = tenant::parse(name)?;
        tenant::change(&settings()?, dry, what, &tenant)
    };
    // A name without a slash has an app of its own.
    let on_own = |name: &str, command: &str, what| {
        if name.contains('/') {
            let tenant = tenant::parse(name)?;
            return Err(Error::new(format!("{command} is for a tenant with an app of its own; {tenant} is on the shared one")));
        }
        own::change(&settings()?, dry, name, what)
    };
    match command {
        TenantCommand::InitRoot => tenant::init_root(&settings()?, dry),
        TenantCommand::Add(Name { tenant }) => on(&tenant, plan::Change::Add),
        TenantCommand::RotateKey(Name { tenant }) if !tenant.contains('/') => on_own(&tenant, "rotate-key", own::Change::RotateKey),
        TenantCommand::RotateKey(Name { tenant }) => on(&tenant, plan::Change::RotateKey),
        TenantCommand::Remove { name, yes: true } => on(&name.tenant, plan::Change::Remove),
        TenantCommand::Remove { name, .. } => {
            Err(Error::new(format!("remove revokes the key of {}; add --yes", tenant::parse(&name.tenant)?)))
        }
        TenantCommand::Show(Name { tenant }) if !tenant.contains('/') => own::show(&settings()?, &tenant),
        TenantCommand::Show(Name { tenant }) => {
            let tenant = tenant::parse(&tenant)?;
            tenant::show(&settings()?, dry, &tenant)
        }
        TenantCommand::List => tenant::list(&settings()?),
        TenantCommand::Destroy { name, yes } => on_own(&name.tenant, "destroy", own::Change::Destroy { yes }),
        TenantCommand::Executors { name, count, yes } => on_own(&name.tenant, "executors", own::Change::Executors { count, yes }),
        TenantCommand::Deploy(name) => on_own(&name.tenant, "deploy", own::Change::Deploy),
        TenantCommand::Create(_) => Err(Error::new("no app is made for a tenant any more: run 'grotz tenant add owner/repo'")),
    }
}

fn run_pool(dry: bool, command: PoolCommand) -> Result<()> {
    let settings = Settings::from_env()?;
    match command {
        PoolCommand::Status => pool::status(&settings),
        PoolCommand::Count { count, yes } => pool::change(&settings, dry, pool::Change::Count { want: count, yes }),
        PoolCommand::Deploy => pool::change(&settings, dry, pool::Change::Deploy),
        PoolCommand::AdoptExecutor { app } => pool::change(&settings, dry, pool::Change::AdoptExecutor(&app)),
        PoolCommand::AdoptMain { app, yes } => pool::change(&settings, dry, pool::Change::AdoptMain { app: &app, yes }),
        PoolCommand::DeployExecutors { .. } if dry => Err(Error::new("deploy-executors has no dry run")),
        PoolCommand::DeployExecutors { check } => pool::deploy_executors(&settings, check),
    }
}
