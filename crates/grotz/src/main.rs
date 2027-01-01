//! Runs grotz from the owner's machine: who its tenants are, and their keys (README, "One for each tenant").
//!
//! A command looks at what there is, plans its change as data (`plan`), and then takes the steps one at a time
//! (`live`). `--dry-run` prints them instead. The executors and the deploys are to be made the same way.

mod error;
mod files;
mod fly;
mod idle;
mod live;
mod plan;
mod secret;
mod settings;
mod tenant;
mod tenants;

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
}

#[derive(Args)]
struct Name {
    /// The repository, owner/repo
    #[arg(value_name = "OWNER/REPO")]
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
    // For who still types these: where they went.
    #[command(hide = true)]
    Create(Rest),
    #[command(hide = true)]
    Destroy(Rest),
    #[command(hide = true)]
    Executors(Rest),
    #[command(hide = true)]
    Deploy(Rest),
}

#[derive(Args)]
struct Rest {
    #[arg(trailing_var_arg = true, allow_hyphen_values = true)]
    rest: Vec<String>,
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
    let Command::Tenant { dry_run, command } = cli.command;
    let on = |name: Name, what| {
        let tenant = tenant::parse(&name.tenant)?;
        tenant::change(&Settings::from_env()?, dry_run, what, &tenant)
    };
    match command {
        TenantCommand::InitRoot => tenant::init_root(&Settings::from_env()?, dry_run),
        TenantCommand::Add(name) => on(name, plan::Change::Add),
        TenantCommand::RotateKey(name) => on(name, plan::Change::RotateKey),
        TenantCommand::Remove { name, yes: true } => on(name, plan::Change::Remove),
        TenantCommand::Remove { name, .. } => {
            Err(Error::new(format!("remove revokes the key of {}; add --yes", tenant::parse(&name.tenant)?)))
        }
        TenantCommand::Show(name) => {
            let tenant = tenant::parse(&name.tenant)?;
            tenant::show(&Settings::from_env()?, dry_run, &tenant)
        }
        TenantCommand::List => tenant::list(&Settings::from_env()?),
        TenantCommand::Create(_) => Err(Error::new("no app is made for a tenant any more: run 'grotz tenant add owner/repo'")),
        TenantCommand::Destroy(_) | TenantCommand::Executors(_) | TenantCommand::Deploy(_) => {
            Err(Error::new("that is for a tenant with its own app, not for one on the pool; tenant.sh still does it"))
        }
    }
}
