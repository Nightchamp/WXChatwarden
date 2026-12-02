use pyo3::prelude::*;
use pyo3::types::PyModule;

mod media;
mod message;
mod sqlite;
#[cfg(target_os = "linux")]
mod wal;

#[pymodule]
fn _rust_accel(module: &Bound<'_, PyModule>) -> PyResult<()> {
    module.add_function(wrap_pyfunction!(message::type49_parts, module)?)?;
    module.add_function(wrap_pyfunction!(media::animation_sheet, module)?)?;
    module.add_function(wrap_pyfunction!(sqlite::read_delta_rows, module)?)?;
    module.add_function(wrap_pyfunction!(sqlite::sqlite_identity, module)?)?;
    #[cfg(target_os = "linux")]
    module.add_class::<wal::Inotify>()?;
    Ok(())
}
