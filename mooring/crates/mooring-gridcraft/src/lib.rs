//! GridCraft cell inputs for Mooring. Not connected to a session or an editor.
//!
//! The host decides which method a change reaches from its authenticated
//! participant: the two traits prepare an agent's change, `prepare_human` a
//! person's. The payload never says who wrote it.
mod collision;
mod state;

pub use collision::{
    human_may_replace, HumanCollision, CELL_CHANGED, CELL_TAKEN_BY_AGENT, HUMAN_COLLISION,
};
pub use state::{cell_target, sheet_target, Cell, Input, InvalidState, State, Writer, MAX_TARGETS};

use mooring_core::{
    adapter::{CausalPrepareAdapter, PrepareAdapter, Prepared, PreparedCandidate, PreparedFailure},
    causal::{CausalContext, CausalPrepareContext, CausalWorkingTargets},
    prepare::{ConfirmedContext, ContextError, WorkingTargets},
};
use mooring_protocol::{
    AtomicChange, Counter, ErrorCode, Operation, PrepareContext, PreparedOperationEffects,
    TargetEffect, TargetIdentity, TargetVersion,
};
use serde::Deserialize;
use serde_json::Value;

pub const STRUCTURE_CHANGED: &str = "structure_changed";
pub const SHEET_DELETED: &str = "sheet_deleted";

pub struct GridCraftAdapter;

/// Both are nonterminal: the change stays pending, nothing was rejected.
#[derive(Debug, PartialEq, Eq)]
pub enum PrepareError {
    State,
    Context,
}

/// A person's saved input that an agent's operation replaced. The host tells
/// its author; the input itself also stays in the document's history.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Replaced {
    pub target_id: String,
    pub by_op: String,
    pub cell: Cell,
}

#[derive(Debug)]
pub struct Candidate {
    checkpoint: Vec<u8>,
    effects: Vec<PreparedOperationEffects>,
    inventory: Vec<TargetIdentity>,
    replaced: Vec<Replaced>,
}
impl Candidate {
    pub fn replaced(&self) -> &[Replaced] {
        &self.replaced
    }
}
impl PreparedCandidate for Candidate {
    fn checkpoint_bytes(&self) -> &[u8] {
        &self.checkpoint
    }
    fn effects(&self) -> &[PreparedOperationEffects] {
        &self.effects
    }
    fn inventory(&self) -> &[TargetIdentity] {
        &self.inventory
    }
}

impl PrepareAdapter for GridCraftAdapter {
    type Candidate = Candidate;
    type Error = PrepareError;

    fn validate_checkpoint(&self, checkpoint: &[u8]) -> Result<Vec<TargetIdentity>, PrepareError> {
        Ok(restore(checkpoint)?.inventory())
    }
    fn prepare_atomic(
        &self,
        checkpoint: &[u8],
        change: &AtomicChange,
        context: &PrepareContext,
    ) -> Result<Prepared<Candidate>, PrepareError> {
        let state = restore(checkpoint)?;
        match ConfirmedContext::qualify(context, change, &state.inventory()) {
            Ok(confirmed) => prepare(
                state,
                change,
                Working::Strict(confirmed.working()),
                Author::Agent,
            ),
            Err(error) => context_failure(error, change, context.document_revision),
        }
    }
}
impl CausalPrepareAdapter for GridCraftAdapter {
    fn prepare_atomic_causal(
        &self,
        checkpoint: &[u8],
        change: &AtomicChange,
        context: &CausalPrepareContext,
    ) -> Result<Prepared<Candidate>, PrepareError> {
        prepare_causal(checkpoint, change, context, Author::Agent)
    }
}
impl GridCraftAdapter {
    /// A person's change. The caller has authenticated them and their right to
    /// edit. One cell per change: Mooring refuses a change as a whole, so a
    /// pasted block in one change would lose every cell to a single collision.
    pub fn prepare_human(
        &self,
        checkpoint: &[u8],
        change: &AtomicChange,
        context: &CausalPrepareContext,
    ) -> Result<Prepared<Candidate>, PrepareError> {
        prepare_causal(checkpoint, change, context, Author::Human(&context.targets))
    }
}

/// A person's collision check also needs the saved versions.
#[derive(Clone, Copy)]
enum Author<'a> {
    Agent,
    Human(&'a [TargetVersion]),
}

enum Working<'a> {
    Strict(WorkingTargets<'a>),
    Causal(CausalWorkingTargets<'a>),
}
impl Working<'_> {
    fn check(&mut self, op_id: &str) -> Result<(), ContextError> {
        match self {
            Self::Strict(working) => working.check_current_reads(op_id),
            Self::Causal(working) => working.check_current_reads(op_id),
        }
    }
    fn advance(&mut self, op_id: &str, effects: &[TargetEffect]) -> Result<(), ContextError> {
        match self {
            Self::Strict(working) => working.advance_effects(op_id, effects),
            Self::Causal(working) => working.advance_effects(op_id, effects),
        }
    }
}

#[derive(Deserialize)]
#[serde(tag = "kind", deny_unknown_fields)]
enum Command {
    #[serde(rename = "cell.set")]
    Set {
        sheet: String,
        cell: String,
        input: WireInput,
    },
    #[serde(rename = "cell.clear")]
    Clear { sheet: String, cell: String },
}
#[derive(Deserialize)]
#[serde(
    tag = "type",
    content = "value",
    rename_all = "lowercase",
    deny_unknown_fields
)]
enum WireInput {
    Number(f64),
    Text(String),
    Bool(bool),
    Formula(String),
}

struct Write {
    sheet: String,
    address: String,
    input: Input,
    /// A person's last known version of the cell; `None` is "never changed".
    seen: Option<Counter>,
}

fn restore(checkpoint: &[u8]) -> Result<State, PrepareError> {
    State::from_bytes(checkpoint).map_err(|_| PrepareError::State)
}

fn prepare_causal(
    checkpoint: &[u8],
    change: &AtomicChange,
    context: &CausalPrepareContext,
    author: Author<'_>,
) -> Result<Prepared<Candidate>, PrepareError> {
    let state = restore(checkpoint)?;
    match CausalContext::qualify(context, change, &state.inventory()) {
        Ok(qualified) => prepare(state, change, Working::Causal(qualified.working()), author),
        Err(error) => context_failure(error, change, context.document_revision),
    }
}

fn prepare(
    mut state: State,
    change: &AtomicChange,
    mut working: Working<'_>,
    author: Author<'_>,
) -> Result<Prepared<Candidate>, PrepareError> {
    if matches!(author, Author::Human(_)) && change.operations.len() != 1 {
        return Ok(reject(
            &change.operations[0],
            ErrorCode::InvalidRequest,
            "one cell per change",
        ));
    }
    let mut effects = Vec::with_capacity(change.operations.len());
    let mut replaced = Vec::new();
    for operation in &change.operations {
        let Some(write) = decode(operation, author) else {
            return Ok(reject(
                operation,
                ErrorCode::InvalidRequest,
                "invalid GridCraft command",
            ));
        };
        // The sheet is the only declared read. It ties the position to the
        // layout its author saw. Naming the written cell would let a person's
        // newer input refuse an agent, so neither author may do it.
        let [read] = operation.read_preconditions.as_slice() else {
            return Ok(reject(
                operation,
                ErrorCode::InvalidRequest,
                "sheet read required",
            ));
        };
        if read.target_id != sheet_target(&write.sheet) || read.structure_revision.is_none() {
            return Ok(reject(
                operation,
                ErrorCode::InvalidRequest,
                "sheet read required",
            ));
        }
        if working.check(&operation.op_id).is_err() {
            // A sheet cannot change inside a change that only writes cells.
            return Err(PrepareError::Context);
        }

        let target_id = cell_target(&write.sheet, &write.address);
        let saved = state.cell(&write.sheet, &write.address).cloned();
        let same = saved.as_ref().is_some_and(|cell| cell.input == write.input);
        if let Author::Human(versions) = author {
            let current = versions
                .iter()
                .find(|version| version.target_id == target_id)
                .map(|version| version.revision);
            if write.seen > current {
                return Ok(reject(
                    operation,
                    ErrorCode::InvalidRequest,
                    "unknown cell version",
                ));
            }
            if let Some(cell) = &saved {
                // Typing on before the first input is confirmed is no collision.
                let seen = write.seen == current || operation.dependencies.contains(&cell.op);
                if let (false, Err(reason)) =
                    (same, human_may_replace(HUMAN_COLLISION, seen, cell.by))
                {
                    return Ok(reject(operation, ErrorCode::PreconditionFailed, reason));
                }
            }
        }

        let by = match author {
            Author::Agent => Writer::Agent,
            Author::Human(_) => Writer::Human,
        };
        let mut targets = Vec::new();
        if !same {
            if saved.is_none() && state.target_count() >= MAX_TARGETS {
                return Ok(reject(
                    operation,
                    ErrorCode::CapacityExhausted,
                    "too many changed cells",
                ));
            }
            targets.push(TargetEffect {
                target_id: target_id.clone(),
                content_changed: true,
                structure_changed: saved.is_none(),
                created: saved.is_none(),
                deleted: false,
            });
        }
        // An agent that confirms a person's input now holds the cell. A person
        // who repeats the saved input takes nothing over.
        if !same || by == Writer::Agent {
            state.put(
                &write.sheet,
                &write.address,
                Cell {
                    input: write.input,
                    by,
                    op: operation.op_id.clone(),
                },
            );
        }
        if let (false, Writer::Agent, Some(cell)) = (same, by, saved) {
            if cell.by == Writer::Human {
                replaced.push(Replaced {
                    target_id,
                    by_op: operation.op_id.clone(),
                    cell,
                });
            }
        }
        working
            .advance(&operation.op_id, &targets)
            .map_err(|_| PrepareError::Context)?;
        effects.push(PreparedOperationEffects {
            op_id: operation.op_id.clone(),
            targets,
        });
    }
    Ok(Prepared::Candidate(Candidate {
        checkpoint: state.to_bytes(),
        inventory: state.inventory(),
        effects,
        replaced,
    }))
}

fn decode(operation: &Operation, author: Author<'_>) -> Option<Write> {
    let mut payload = operation.payload.clone();
    let seen = match (author, payload.remove("seen")) {
        (Author::Agent, None) | (Author::Human(_), Some(Value::Null)) => None,
        (Author::Human(_), Some(Value::String(text))) => Some(Counter::try_from(text).ok()?),
        _ => return None,
    };
    let (sheet, address, input) = match serde_json::from_value(Value::Object(payload)).ok()? {
        Command::Clear { sheet, cell } => (sheet, cell, Input::Blank),
        Command::Set { sheet, cell, input } => {
            let input = match input {
                WireInput::Number(value) => Input::number(value)?,
                WireInput::Text(text) if text.is_empty() => Input::Blank,
                WireInput::Text(text) => Input::Text(text),
                WireInput::Bool(value) => Input::Bool(value),
                WireInput::Formula(text) => Input::Formula(text),
            };
            (sheet, cell, input)
        }
    };
    (state::valid_sheet(&sheet) && state::valid_address(&address) && input.valid()).then_some(
        Write {
            sheet,
            address,
            input,
            seen,
        },
    )
}

fn reject(operation: &Operation, code: ErrorCode, message: &str) -> Prepared<Candidate> {
    Prepared::Rejected(PreparedFailure {
        operation_id: operation.op_id.clone(),
        code,
        message: message.into(),
    })
}

fn context_failure(
    error: ContextError,
    change: &AtomicChange,
    document_revision: Counter,
) -> Result<Prepared<Candidate>, PrepareError> {
    let ContextError::Read(mut failure) = error else {
        return Err(PrepareError::Context);
    };
    // Name the reason only for an operation that reads just its sheet. One from
    // the future, or with a read it may not declare, keeps the protocol's text.
    let sheet_only = change.operations.iter().any(|operation| {
        operation.op_id == failure.operation_id
            && operation.base_revision <= document_revision
            && operation
                .read_preconditions
                .iter()
                .all(|read| !read.target_id.contains("/c:"))
    });
    match failure.code {
        ErrorCode::PreconditionFailed if sheet_only => failure.message = STRUCTURE_CHANGED.into(),
        ErrorCode::TargetDeleted if sheet_only => failure.message = SHEET_DELETED.into(),
        _ => {}
    }
    Ok(Prepared::Rejected(failure))
}
