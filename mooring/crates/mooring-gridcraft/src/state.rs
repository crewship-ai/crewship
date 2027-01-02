//! The adapter's checkpoint: cell inputs changed since one saved workbook.
use mooring_protocol::{wire::valid_identifier, TargetIdentity};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

const FORMAT: u32 = 1;
/// The protocol's own inventory limit, sheets and changed cells together.
pub const MAX_TARGETS: usize = 65_536;
const MAX_COLUMN: u32 = 16_384;
const MAX_ROW: u32 = 1_048_576;
/// Excel's limits, in UTF-16 units.
const MAX_TEXT: usize = 32_767;
const MAX_FORMULA: usize = 8_192;

#[derive(Debug, PartialEq, Eq)]
pub struct InvalidState;

/// Who saved the input last. Always the host's authenticated answer.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Writer {
    Agent,
    Human,
}

/// What somebody typed, never a calculated result.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(
    tag = "type",
    content = "value",
    rename_all = "lowercase",
    deny_unknown_fields
)]
pub enum Input {
    Blank,
    /// Shortest exact decimal text, so a checkpoint cannot drift when reread.
    Number(String),
    Text(String),
    Bool(bool),
    /// Without the leading `=`, as a workbook stores it.
    Formula(String),
}
impl Input {
    pub fn number(value: f64) -> Option<Self> {
        // `-0.0 + 0.0` is `0.0`: both zeros are one input.
        value
            .is_finite()
            .then(|| Self::Number(format!("{:?}", value + 0.0)))
    }
    pub(crate) fn valid(&self) -> bool {
        match self {
            Self::Blank | Self::Bool(_) => true,
            Self::Number(text) => text
                .parse::<f64>()
                .ok()
                .and_then(Self::number)
                .is_some_and(|same| same == *self),
            Self::Text(text) => !text.is_empty() && text.encode_utf16().count() <= MAX_TEXT,
            Self::Formula(text) => {
                !text.is_empty()
                    && !text.starts_with('=')
                    && text.encode_utf16().count() <= MAX_FORMULA
            }
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Cell {
    pub input: Input,
    pub by: Writer,
    /// The operation that saved this input.
    pub op: String,
}

/// A cell missing here is unchanged since `base`; it is not an empty cell.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct State {
    format: u32,
    base: String,
    sheets: BTreeMap<String, BTreeMap<String, Cell>>,
}
impl State {
    /// `base` names the saved workbook version; `sheets` are its stable sheet IDs.
    pub fn new(base: &str, sheets: &[&str]) -> Result<Self, InvalidState> {
        let state = Self {
            format: FORMAT,
            base: base.into(),
            sheets: sheets
                .iter()
                .map(|id| ((*id).into(), BTreeMap::new()))
                .collect(),
        };
        if state.sheets.len() != sheets.len() || !state.valid() {
            return Err(InvalidState);
        }
        Ok(state)
    }
    pub fn from_bytes(bytes: &[u8]) -> Result<Self, InvalidState> {
        let state: Self = serde_json::from_slice(bytes).map_err(|_| InvalidState)?;
        // One state has one encoding, so equal states have equal digests.
        if !state.valid() || state.to_bytes() != bytes {
            return Err(InvalidState);
        }
        Ok(state)
    }
    pub fn to_bytes(&self) -> Vec<u8> {
        serde_json::to_vec(self).expect("string-keyed state always encodes")
    }
    pub fn base(&self) -> &str {
        &self.base
    }
    /// `address` is `<column>:<row>`, both counted from one.
    pub fn cell(&self, sheet: &str, address: &str) -> Option<&Cell> {
        self.sheets.get(sheet)?.get(address)
    }
    pub(crate) fn put(&mut self, sheet: &str, address: &str, cell: Cell) {
        if let Some(cells) = self.sheets.get_mut(sheet) {
            cells.insert(address.into(), cell);
        }
    }
    pub(crate) fn target_count(&self) -> usize {
        self.sheets.values().map(|cells| cells.len() + 1).sum()
    }
    pub fn inventory(&self) -> Vec<TargetIdentity> {
        let mut ids = Vec::with_capacity(self.target_count());
        for (sheet, cells) in &self.sheets {
            ids.push(sheet_target(sheet));
            ids.extend(cells.keys().map(|address| cell_target(sheet, address)));
        }
        ids.sort();
        ids.into_iter()
            .map(|target_id| TargetIdentity {
                target_id,
                deleted: false,
            })
            .collect()
    }
    fn valid(&self) -> bool {
        self.format == FORMAT
            && valid_identifier(&self.base)
            && !self.sheets.is_empty()
            && self.target_count() <= MAX_TARGETS
            && self.sheets.iter().all(|(sheet, cells)| {
                valid_sheet(sheet)
                    && cells.iter().all(|(address, cell)| {
                        valid_address(address) && cell.input.valid() && valid_identifier(&cell.op)
                    })
            })
    }
}

pub fn sheet_target(sheet: &str) -> String {
    format!("s:{sheet}")
}
pub fn cell_target(sheet: &str, address: &str) -> String {
    format!("s:{sheet}/c:{address}")
}
pub(crate) fn valid_sheet(sheet: &str) -> bool {
    (1..=64).contains(&sheet.len())
        && sheet
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}
pub(crate) fn valid_address(address: &str) -> bool {
    let index = |text: &str, max: u32| {
        text.parse::<u32>()
            .is_ok_and(|value| (1..=max).contains(&value) && value.to_string() == text)
    };
    address
        .split_once(':')
        .is_some_and(|(column, row)| index(column, MAX_COLUMN) && index(row, MAX_ROW))
}
