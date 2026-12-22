//! Two people and an agent on one sheet, against a host that keeps versions the
//! way Mooring does: one revision per operation, one version per target.
use mooring_collab::dispatch::Registration;
use mooring_core::{
    adapter::{PrepareAdapter, Prepared, PreparedCandidate},
    causal::{CausalPrepareContext, EntryVersion, QualifiedRead},
};
use mooring_gridcraft::{
    cell_target, human_may_replace, sheet_target, Candidate, GridCraftAdapter, HumanCollision,
    Input, PrepareError, State, Writer, CELL_CHANGED, CELL_TAKEN_BY_AGENT, HUMAN_COLLISION,
    STRUCTURE_CHANGED,
};
use mooring_protocol::{
    canonical::fingerprint_atomic, control, AtomicChange, Counter, ErrorCode, Operation,
    PrepareContext, PrepareContextReadPolicy, PreparedOperationRevision, Scope, TargetVersion,
    Versions,
};
use serde_json::{json, Value};
use std::collections::BTreeMap;

const SHEET: &str = "sheet1";
type Rejection = (ErrorCode, String);

struct Host {
    checkpoint: Vec<u8>,
    revision: u64,
    targets: BTreeMap<String, TargetVersion>,
}
impl Host {
    fn new() -> Self {
        Self {
            checkpoint: State::new("workbook-v1", &[SHEET]).unwrap().to_bytes(),
            revision: 0,
            targets: [(sheet_target(SHEET), version(&sheet_target(SHEET), 0))].into(),
        }
    }
    fn state(&self) -> State {
        State::from_bytes(&self.checkpoint).unwrap()
    }
    fn input(&self, address: &str) -> Option<Input> {
        self.state()
            .cell(SHEET, address)
            .map(|cell| cell.input.clone())
    }
    /// The version of a cell as an author sees it right now.
    fn seen(&self, address: &str) -> Value {
        self.targets
            .get(&cell_target(SHEET, address))
            .map_or(Value::Null, |target| json!(target.revision))
    }
    fn structure(&self) -> u64 {
        self.targets[&sheet_target(SHEET)].structure_revision.0
    }
    /// Stands in for an inserted row: positions now mean something else.
    fn change_structure(&mut self) {
        self.revision += 1;
        let sheet = self.targets.get_mut(&sheet_target(SHEET)).unwrap();
        sheet.revision = Counter(self.revision);
        sheet.structure_revision = Counter(self.revision);
    }
    fn context(&self, change: &AtomicChange) -> CausalPrepareContext {
        let mut qualified_reads = Vec::new();
        for operation in &change.operations {
            for (index, read) in operation.read_preconditions.iter().enumerate() {
                let target = self.targets.get(&read.target_id);
                qualified_reads.push(QualifiedRead {
                    op_id: operation.op_id.clone(),
                    read_index: index as u32,
                    target_id: read.target_id.clone(),
                    observed_revision: read.revision,
                    observed_structure_revision: read.structure_revision,
                    entry: target.map(|target| EntryVersion {
                        revision: target.revision,
                        structure_revision: target.structure_revision,
                        deleted: target.deleted,
                    }),
                    covered: target.is_some_and(|target| target.revision == read.revision),
                });
            }
        }
        CausalPrepareContext {
            document_revision: Counter(self.revision),
            targets: self.targets.values().cloned().collect(),
            operation_revisions: self.labels(change),
            qualified_reads,
        }
    }
    fn labels(&self, change: &AtomicChange) -> Vec<PreparedOperationRevision> {
        change
            .operations
            .iter()
            .zip(self.revision + 1..)
            .map(|(operation, revision)| PreparedOperationRevision {
                op_id: operation.op_id.clone(),
                revision: Counter(revision),
            })
            .collect()
    }
    fn save(&mut self, change: &AtomicChange, prepared: Prepared<Candidate>) -> Saved {
        let candidate = match prepared {
            Prepared::Rejected(failure) => {
                let failure = failure.qualify(change).unwrap();
                return Err((failure.code().clone(), failure.message().into()));
            }
            Prepared::Candidate(candidate) => candidate,
        };
        for effects in candidate.effects() {
            self.revision += 1;
            for effect in &effects.targets {
                let target = self
                    .targets
                    .entry(effect.target_id.clone())
                    .or_insert_with(|| version(&effect.target_id, self.revision));
                target.revision = Counter(self.revision);
            }
        }
        self.checkpoint = candidate.checkpoint_bytes().to_vec();
        let known: Vec<_> = candidate.inventory().iter().map(|t| &t.target_id).collect();
        assert_eq!(known, self.targets.keys().collect::<Vec<_>>());
        Ok(candidate)
    }
    fn human(&mut self, operation: Operation) -> Saved {
        let change = change(vec![operation]);
        let context = self.context(&change);
        let prepared = GridCraftAdapter
            .prepare_human(&self.checkpoint, &change, &context)
            .unwrap();
        self.save(&change, prepared)
    }
    fn agent(&mut self, operations: Vec<Operation>) -> Saved {
        let change = change(operations);
        let context = PrepareContext {
            read_policy: PrepareContextReadPolicy::AgentConfirmedCurrent,
            document_revision: Counter(self.revision),
            targets: self.targets.values().cloned().collect(),
            operation_revisions: self.labels(&change),
        };
        let prepared = GridCraftAdapter
            .prepare_atomic(&self.checkpoint, &change, &context)
            .unwrap();
        self.save(&change, prepared)
    }
}
type Saved = Result<Candidate, Rejection>;

fn version(target_id: &str, revision: u64) -> TargetVersion {
    TargetVersion {
        target_id: target_id.into(),
        revision: Counter(revision),
        structure_revision: Counter(revision),
        deleted: false,
    }
}
fn change(operations: Vec<Operation>) -> AtomicChange {
    AtomicChange {
        change_id: "change".into(),
        operations,
        membership_hash: "checked-by-the-dispatcher".into(),
        task_id: None,
    }
}
fn operation(id: &str, structure: u64, payload: Value) -> Operation {
    serde_json::from_value(json!({
        "op_id": id, "fingerprint": "checked-by-the-dispatcher", "participant_ref": "host",
        "base_revision": "0", "dependencies": [], "payload": payload,
        "read_preconditions": [{
            "target_id": sheet_target(SHEET),
            "revision": structure.to_string(), "structure_revision": structure.to_string(),
        }],
    }))
    .unwrap()
}
fn set(address: &str, text: &str) -> Value {
    json!({"kind": "cell.set", "sheet": SHEET, "cell": address,
        "input": {"type": "text", "value": text}})
}
fn by_agent(id: &str, address: &str, text: &str) -> Operation {
    operation(id, 0, set(address, text))
}
fn by_human(id: &str, address: &str, text: &str, seen: Value) -> Operation {
    let mut payload = set(address, text);
    payload["seen"] = seen;
    operation(id, 0, payload)
}
fn text(value: &str) -> Option<Input> {
    Some(Input::Text(value.into()))
}
fn stale(reason: &str) -> Rejection {
    (ErrorCode::PreconditionFailed, reason.into())
}

#[test]
fn a_concurrent_agent_keeps_the_cell_in_every_order_of_arrival() {
    for order in [
        [0, 1, 2],
        [0, 2, 1],
        [1, 0, 2],
        [1, 2, 0],
        [2, 0, 1],
        [2, 1, 0],
    ] {
        let mut host = Host::new();
        let mut agent_saved = false;
        let mut human_saved = None;
        for author in order {
            if author == 0 {
                let saved = host.agent(vec![by_agent("agent", "1:1", "agent")]).unwrap();
                // The person whose input was replaced can be told, with the input.
                let replaced: Vec<_> = saved
                    .replaced()
                    .iter()
                    .map(|replaced| replaced.cell.op.as_str())
                    .collect();
                assert_eq!(replaced, Vec::from_iter(human_saved), "{order:?}");
                agent_saved = true;
                continue;
            }
            let name = ["", "jana", "petr"][author];
            let result = host.human(by_human(name, "1:1", name, Value::Null));
            let expected = if agent_saved {
                Err(stale(CELL_TAKEN_BY_AGENT))
            } else if human_saved.is_some() {
                Err(stale(CELL_CHANGED))
            } else {
                human_saved = Some(name);
                Ok(())
            };
            assert_eq!(result.map(|_| ()), expected, "{order:?}");
        }
        assert_eq!(host.input("1:1"), text("agent"), "{order:?}");
    }
}

#[test]
fn a_person_who_saw_the_agents_input_may_change_it() {
    let mut host = Host::new();
    host.agent(vec![by_agent("agent", "1:1", "agent")]).unwrap();
    let seen = host.seen("1:1");
    host.human(by_human("jana", "1:1", "jana", seen)).unwrap();
    let petr = host.human(by_human("petr", "1:1", "petr", Value::Null));
    assert_eq!(petr.unwrap_err(), stale(CELL_CHANGED));
    assert_eq!(host.input("1:1"), text("jana"));
}

#[test]
fn an_agents_older_operation_replaces_newer_input_of_people() {
    let mut host = Host::new();
    let older = by_agent("agent", "1:1", "agent");
    host.human(by_human("jana", "1:1", "jana", Value::Null))
        .unwrap();
    let seen = host.seen("1:1");
    host.human(by_human("petr", "1:1", "petr", seen)).unwrap();
    let saved = host.agent(vec![older]).unwrap();
    assert_eq!(saved.replaced().len(), 1);
    assert_eq!(saved.replaced()[0].cell.op, "petr");
    assert_eq!(saved.replaced()[0].by_op, "agent");
    assert_eq!(host.input("1:1"), text("agent"));
}

#[test]
fn the_rule_for_two_people_is_one_value_and_never_beats_an_agent() {
    use HumanCollision::{FirstSavedWins, LastSavedWins};
    assert_eq!(HUMAN_COLLISION, FirstSavedWins);
    for rule in [FirstSavedWins, LastSavedWins] {
        assert_eq!(
            human_may_replace(rule, false, Writer::Agent),
            Err(CELL_TAKEN_BY_AGENT)
        );
        for writer in [Writer::Agent, Writer::Human] {
            assert_eq!(human_may_replace(rule, true, writer), Ok(()));
        }
    }
    assert_eq!(
        human_may_replace(FirstSavedWins, false, Writer::Human),
        Err(CELL_CHANGED)
    );
    assert_eq!(
        human_may_replace(LastSavedWins, false, Writer::Human),
        Ok(())
    );
}

#[test]
fn a_pasted_block_loses_only_the_cell_that_collides() {
    let mut host = Host::new();
    let paste: Vec<_> = (1..=50)
        .map(|row| {
            by_human(
                &format!("p{row}"),
                &format!("1:{row}"),
                "paste",
                Value::Null,
            )
        })
        .collect();
    host.agent(vec![by_agent("agent", "1:7", "agent")]).unwrap();
    let rejected: Vec<_> = paste
        .into_iter()
        .filter_map(|operation| {
            let id = operation.op_id.clone();
            host.human(operation).err().map(|error| (id, error))
        })
        .collect();
    assert_eq!(rejected, [("p7".to_string(), stale(CELL_TAKEN_BY_AGENT))]);
    for row in 1..=50 {
        let expected = if row == 7 { "agent" } else { "paste" };
        assert_eq!(host.input(&format!("1:{row}")), text(expected));
    }
    // The same block as one change would be refused whole, so it is not accepted.
    let block = change(vec![
        by_human("a", "2:1", "x", Value::Null),
        by_human("b", "2:2", "x", Value::Null),
    ]);
    let prepared = GridCraftAdapter
        .prepare_human(&host.checkpoint, &block, &host.context(&block))
        .unwrap();
    assert_eq!(
        host.save(&block, prepared).unwrap_err().0,
        ErrorCode::InvalidRequest
    );
}

#[test]
fn typing_on_before_confirmation_is_no_collision_with_oneself() {
    let next = || {
        let mut next = by_human("second", "1:1", "second", Value::Null);
        next.dependencies = vec!["first".into()];
        next
    };
    let first = || by_human("first", "1:1", "first", Value::Null);
    let mut host = Host::new();
    host.human(first()).unwrap();
    host.human(next()).unwrap();
    assert_eq!(host.input("1:1"), text("second"));

    let mut host = Host::new();
    host.human(first()).unwrap();
    host.agent(vec![by_agent("agent", "1:1", "agent")]).unwrap();
    assert_eq!(host.human(next()).unwrap_err(), stale(CELL_TAKEN_BY_AGENT));
}

#[test]
fn a_changed_layout_refuses_old_positions_from_everybody() {
    let mut host = Host::new();
    host.human(by_human("jana", "1:3", "jana", Value::Null))
        .unwrap();
    host.change_structure();
    let before = host.checkpoint.clone();
    let agent = host.agent(vec![by_agent("agent", "1:3", "agent")]);
    assert_eq!(agent.unwrap_err(), stale(STRUCTURE_CHANGED));
    let seen = host.seen("1:3");
    let human = host.human(by_human("petr", "1:3", "petr", seen));
    assert_eq!(human.unwrap_err(), stale(STRUCTURE_CHANGED));
    assert_eq!(host.checkpoint, before);
    let current = operation("agent-2", host.structure(), set("1:3", "agent"));
    host.agent(vec![current]).unwrap();
    assert_eq!(host.input("1:3"), text("agent"));
}

#[test]
fn an_equal_input_changes_no_version() {
    let mut host = Host::new();
    host.human(by_human("jana", "1:1", "same", Value::Null))
        .unwrap();
    let seen = host.seen("1:1");
    host.human(by_human("petr", "1:1", "same", Value::Null))
        .unwrap();
    assert_eq!(host.state().cell(SHEET, "1:1").unwrap().op, "jana");
    let saved = host.agent(vec![by_agent("agent", "1:1", "same")]).unwrap();
    assert!(saved.replaced().is_empty() && saved.effects()[0].targets.is_empty());
    assert_eq!(host.seen("1:1"), seen);
    // The agent confirmed the input, so an older input of a person loses to it.
    let late = host.human(by_human("late", "1:1", "late", Value::Null));
    assert_eq!(late.unwrap_err(), stale(CELL_TAKEN_BY_AGENT));
}

#[test]
fn random_races_settle_every_operation_and_change_no_other_cell() {
    let cells = ["1:1", "1:2", "2:1", "2:2"];
    for seed in 1..=200u64 {
        let mut random = seed;
        let mut pick = |n: u64| {
            random = random
                .wrapping_mul(6_364_136_223_846_793_005)
                .wrapping_add(1);
            (random >> 33) % n
        };
        let mut host = Host::new();
        // What each of the two people last saw in each cell.
        let mut views = vec![vec![Value::Null; cells.len()]; 2];
        // An independent record of who saved each cell last.
        let mut saved: Vec<Option<Writer>> = vec![None; cells.len()];
        for step in 0..60 {
            let (author, index) = (pick(3) as usize, pick(4) as usize);
            let (id, address) = (format!("op{step}"), cells[index]);
            let before = host.state();
            let accepted = if author == 2 {
                host.agent(vec![by_agent(&id, address, &id)]).unwrap();
                saved[index] = Some(Writer::Agent);
                true
            } else {
                if pick(2) == 0 {
                    for (view, address) in views[author].iter_mut().zip(cells) {
                        *view = host.seen(address);
                    }
                }
                let seen = views[author][index].clone();
                let current = seen == host.seen(address);
                match host.human(by_human(&id, address, &id, seen)) {
                    Ok(_) => {
                        assert!(current, "seed {seed} step {step}");
                        saved[index] = Some(Writer::Human);
                        true
                    }
                    Err(error) => {
                        assert!(!current, "seed {seed} step {step}");
                        let reason = match saved[index] {
                            Some(Writer::Agent) => CELL_TAKEN_BY_AGENT,
                            _ => CELL_CHANGED,
                        };
                        assert_eq!(error, stale(reason), "seed {seed} step {step}");
                        false
                    }
                }
            };
            let after = host.state();
            for (other, address) in cells.iter().enumerate() {
                if accepted && other == index {
                    assert_eq!(host.input(address), text(&id));
                } else {
                    assert_eq!(before.cell(SHEET, address), after.cell(SHEET, address));
                }
            }
        }
    }
}

#[test]
fn malformed_operations_are_refused_and_change_nothing() {
    let mut host = Host::new();
    let refused = |host: &mut Host, operation: Operation, human: bool| {
        let before = host.checkpoint.clone();
        let result = if human {
            host.human(operation)
        } else {
            host.agent(vec![operation])
        };
        assert_eq!(result.unwrap_err().0, ErrorCode::InvalidRequest);
        assert_eq!(host.checkpoint, before);
    };
    for address in ["0:1", "01:1", "1", "1:1048577", "16385:1", "A1", "1:+1"] {
        refused(&mut host, by_agent("bad", address, "x"), false);
    }
    for input in [
        json!({"type": "formula", "value": "=1+1"}),
        json!({"type": "text", "value": "x".repeat(32_768)}),
        json!({"type": "error", "value": "x"}),
        json!({"type": "number", "value": "1"}),
    ] {
        let mut payload = set("1:1", "x");
        payload["input"] = input;
        refused(&mut host, operation("bad", 0, payload), false);
    }
    // A person must say what they saw; an agent has nothing to say about it.
    refused(&mut host, by_agent("bad", "1:1", "x"), true);
    refused(&mut host, by_human("bad", "1:1", "x", Value::Null), false);
    refused(&mut host, by_human("bad", "1:1", "x", json!("9")), true);
    // An agent may not make its own write depend on the cell.
    host.human(by_human("jana", "1:1", "jana", Value::Null))
        .unwrap();
    let mut reads_cell = by_agent("bad", "1:1", "x");
    let mut read = reads_cell.read_preconditions[0].clone();
    read.target_id = cell_target(SHEET, "1:1");
    read.revision = host.targets[&read.target_id].revision;
    read.structure_revision = None;
    reads_cell.read_preconditions.push(read);
    refused(&mut host, reads_cell, false);
    let mut no_read = by_agent("bad", "1:1", "x");
    no_read.read_preconditions.clear();
    refused(&mut host, no_read, false);
}

#[test]
fn typed_inputs_and_checkpoints_have_one_form() {
    let mut host = Host::new();
    let inputs = [
        (
            json!({"type": "number", "value": 0.1}),
            Input::Number("0.1".into()),
        ),
        (
            json!({"type": "number", "value": -0.0}),
            Input::Number("0.0".into()),
        ),
        (
            json!({"type": "number", "value": 2}),
            Input::Number("2.0".into()),
        ),
        (json!({"type": "bool", "value": true}), Input::Bool(true)),
        (
            json!({"type": "formula", "value": "A1+1"}),
            Input::Formula("A1+1".into()),
        ),
        (json!({"type": "text", "value": ""}), Input::Blank),
    ];
    for (index, (wire, expected)) in inputs.into_iter().enumerate() {
        let mut payload = set("1:1", "x");
        payload["input"] = wire;
        host.agent(vec![operation(&format!("op{index}"), 0, payload)])
            .unwrap();
        assert_eq!(host.input("1:1"), Some(expected));
    }
    let clear = json!({"kind": "cell.clear", "sheet": SHEET, "cell": "1:2"});
    host.agent(vec![operation("clear", 0, clear)]).unwrap();
    assert_eq!(host.input("1:2"), Some(Input::Blank));

    let valid = String::from_utf8(host.checkpoint.clone()).unwrap();
    assert!(GridCraftAdapter
        .validate_checkpoint(valid.as_bytes())
        .is_ok());
    for broken in [
        format!("{valid} "),
        valid.replacen("\"format\":1", "\"format\":2", 1),
        valid.replacen("1:1", "0:1", 1),
        valid.replacen("workbook-v1", "", 1),
        String::new(),
    ] {
        assert_ne!(broken, valid);
        assert_eq!(
            GridCraftAdapter.validate_checkpoint(broken.as_bytes()),
            Err(PrepareError::State)
        );
    }
}

/// The real dispatcher checks identity, effects and inventory on its own.
#[test]
fn the_private_dispatcher_accepts_an_agents_candidate() {
    let mut host = Host::new();
    host.human(by_human("jana", "1:1", "jana", Value::Null))
        .unwrap();
    let selected: Versions = serde_json::from_value(json!({
        "protocol_version": "0.4.0", "model_version": "1.0.0", "engine_version": "0.1.0",
    }))
    .unwrap();
    let scope: Scope = serde_json::from_value(json!({
        "application_id": "gridcraft", "workspace_id": "workspace", "artifact_id": "artifact",
    }))
    .unwrap();
    let zero = format!("sha256:{}", "0".repeat(64));
    let mut change = change(vec![
        by_agent("agent-1", "1:1", "agent"),
        by_agent("agent-2", "1:2", "agent"),
    ]);
    change.membership_hash = zero.clone();
    for operation in &mut change.operations {
        operation.fingerprint = zero.clone();
        operation.participant_ref = "host-participant".into();
    }
    let change = fingerprint_atomic(&scope, &serde_json::to_vec(&change).unwrap())
        .unwrap()
        .with_fingerprints();
    let sheet = json!({"revision": "0", "structure_revision": "0", "deleted": false});
    let qualified_reads: Vec<_> = ["agent-1", "agent-2"]
        .iter()
        .map(|id| {
            json!({"op_id": id, "read_index": "0", "target_id": sheet_target(SHEET),
                "observed_revision": "0", "observed_structure_revision": "0",
                "entry": sheet, "covered": true})
        })
        .collect();
    let request = json!({
        "type": "prepare_atomic_causal", "request_id": "request", "scope": scope,
        "selected": selected, "control_profile": control::CAUSAL_PROFILE,
        "checkpoint": control::encode_checkpoint(&host.checkpoint).unwrap(), "change": change,
        "context": {
            "read_policy": "agent_dependency_covered",
            "document_revision": host.revision.to_string(),
            "targets": host.targets.values().collect::<Vec<_>>(),
            "operation_revisions": [
                {"op_id": "agent-1", "revision": "2"}, {"op_id": "agent-2", "revision": "3"},
            ],
            "qualified_reads": qualified_reads,
        },
    });
    let registration = Registration {
        application_id: "gridcraft".into(),
        selected,
        adapter: GridCraftAdapter,
    };
    let response = registration
        .respond_causal(&serde_json::to_vec(&request).unwrap())
        .unwrap();
    let response: Value = serde_json::from_slice(&response).unwrap();
    assert_eq!(response["outcome"]["kind"], "candidate");
    let checkpoint = serde_json::from_value(response["outcome"]["checkpoint"].clone()).unwrap();
    let state = State::from_bytes(&control::decode_checkpoint(&checkpoint).unwrap()).unwrap();
    for address in ["1:1", "1:2"] {
        assert_eq!(
            state.cell(SHEET, address).unwrap().input,
            Input::Text("agent".into())
        );
    }
}
