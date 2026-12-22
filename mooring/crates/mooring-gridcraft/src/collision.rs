//! The only place that decides who keeps a cell two authors changed at once.
use crate::state::Writer;

pub const CELL_TAKEN_BY_AGENT: &str = "cell_taken_by_agent";
pub const CELL_CHANGED: &str = "cell_changed";

/// Two people, no agent.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum HumanCollision {
    /// The first saved input stays; the later author gets theirs back unsaved.
    FirstSavedWins,
    /// The later input replaces the first one.
    LastSavedWins,
}

/// Change this one value to change the rule for two people.
pub const HUMAN_COLLISION: HumanCollision = HumanCollision::FirstSavedWins;

/// May a person's input replace what is saved in the cell? `seen` means the
/// author already knew the saved input, which is an ordinary edit. An agent
/// never asks: its operation carries no condition on the cell it writes.
pub fn human_may_replace(
    rule: HumanCollision,
    seen: bool,
    saved_by: Writer,
) -> Result<(), &'static str> {
    match (seen, saved_by, rule) {
        (true, _, _) => Ok(()),
        (false, Writer::Agent, _) => Err(CELL_TAKEN_BY_AGENT),
        (false, Writer::Human, HumanCollision::FirstSavedWins) => Err(CELL_CHANGED),
        (false, Writer::Human, HumanCollision::LastSavedWins) => Ok(()),
    }
}
