use std::str;
use std::time::Duration;

use pyo3::exceptions::PyValueError;
use pyo3::prelude::*;
use pyo3::types::{PyBytes, PyTuple};
use pyo3::IntoPyObjectExt;
use rusqlite::types::{Type, Value, ValueRef};
use rusqlite::{ffi, params, Connection, OpenFlags};

#[pyfunction]
pub fn sqlite_identity() -> usize {
    // Only use the same SQLite library instance as Python. A second copy of
    // SQLite in the same process cannot coordinate its POSIX lock bookkeeping.
    ffi::sqlite3_open_v2 as *const () as usize
}

fn valid_table(table: &str) -> bool {
    table
        .strip_prefix("Msg_")
        .is_some_and(|suffix| suffix.len() == 32 && suffix.bytes().all(|b| b.is_ascii_hexdigit()))
}

fn query(
    path: &str,
    table: &str,
    after: i64,
    limit: i64,
    group: bool,
) -> rusqlite::Result<Vec<Vec<Value>>> {
    let connection = Connection::open_with_flags(
        path,
        OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_NO_MUTEX,
    )?;
    // A lock returns promptly to the Python caller, whose original reader
    // already owns the normal retry/connection-timeout behavior.
    connection.busy_timeout(Duration::ZERO)?;
    let extra = if group {
        ", source, WCDB_CT_source"
    } else {
        ""
    };
    let (predicate, order) = if group {
        ("local_id", "local_id")
    } else {
        ("create_time", "create_time, local_id")
    };
    let mut statement = connection.prepare(&format!(
        "SELECT local_id, server_id, local_type, create_time, real_sender_id, message_content,         WCDB_CT_message_content{extra} FROM [{table}] WHERE {predicate} > ? ORDER BY {order} LIMIT ?"
    ))?;
    let width = statement.column_count();
    let mut rows = statement.query(params![after, limit])?;
    let mut batch = Vec::new();
    let mut payload_budget: usize = 32 * 1024 * 1024;
    while let Some(row) = rows.next()? {
        let mut fields = Vec::with_capacity(width);
        for column in 0..width {
            let reference = row.get_ref(column)?;
            if let ValueRef::Text(data) | ValueRef::Blob(data) = reference {
                payload_budget = payload_budget.checked_sub(data.len()).ok_or_else(|| {
                    rusqlite::Error::SqliteFailure(ffi::Error::new(ffi::SQLITE_TOOBIG), None)
                })?;
            }
            let field = match reference {
                ValueRef::Text(raw) => {
                    let text = str::from_utf8(raw).map_err(|error| {
                        rusqlite::Error::FromSqlConversionFailure(
                            column,
                            Type::Text,
                            Box::new(error),
                        )
                    })?;
                    Value::Text(text.into())
                }
                value => value.into(),
            };
            fields.push(field);
        }
        batch.push(fields);
    }
    Ok(batch)
}

#[pyfunction]
pub fn read_delta_rows(
    py: Python<'_>,
    path: &str,
    table: &str,
    after: i64,
    limit: i64,
    group: bool,
) -> PyResult<Vec<Py<PyTuple>>> {
    if !valid_table(table) || !(0..=10_000).contains(&limit) {
        return Err(PyValueError::new_err(
            "unsupported delta table or batch size",
        ));
    }
    let rows = py
        .detach(|| query(path, table, after, limit, group))
        .map_err(|_| PyValueError::new_err("unable to read plain SQLite batch"))?;
    rows.into_iter()
        .map(|row| {
            let values = row
                .into_iter()
                .map(|value| match value {
                    Value::Null => Ok(py.None()),
                    Value::Integer(v) => v.into_py_any(py),
                    Value::Real(v) => v.into_py_any(py),
                    Value::Text(v) => v.into_py_any(py),
                    Value::Blob(v) => Ok(PyBytes::new(py, &v).into_any().unbind()),
                })
                .collect::<PyResult<Vec<_>>>()?;
            Ok(PyTuple::new(py, values)?.unbind())
        })
        .collect()
}
