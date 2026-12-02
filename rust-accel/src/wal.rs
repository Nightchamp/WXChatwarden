use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};

use pyo3::exceptions::{PyOSError, PyValueError};
use pyo3::prelude::*;
use pyo3::types::PyBytes;

#[pyclass]
pub struct Inotify {
    fd: OwnedFd,
}

type Event = (i32, u32, Py<PyBytes>);

#[pymethods]
impl Inotify {
    #[new]
    fn new() -> PyResult<Self> {
        // The returned file descriptor is owned by this object alone.
        let fd = unsafe { libc::inotify_init1(libc::IN_NONBLOCK | libc::IN_CLOEXEC) };
        if fd < 0 {
            return Err(io::Error::last_os_error().into());
        }
        Ok(Self {
            fd: unsafe { OwnedFd::from_raw_fd(fd) },
        })
    }

    fn fileno(&self) -> i32 {
        self.fd.as_raw_fd()
    }

    fn add_watch(&self, path: &[u8], mask: u32) -> PyResult<i32> {
        let path = CString::new(path).map_err(|_| PyValueError::new_err("invalid watch path"))?;
        let result = unsafe { libc::inotify_add_watch(self.fileno(), path.as_ptr(), mask) };
        if result < 0 {
            Err(io::Error::last_os_error().into())
        } else {
            Ok(result)
        }
    }

    fn read_events(&self, py: Python<'_>) -> PyResult<Vec<Event>> {
        let mut bytes = [0u8; 65_536];
        let length = loop {
            let n = unsafe { libc::read(self.fileno(), bytes.as_mut_ptr().cast(), bytes.len()) };
            if n >= 0 {
                break n as usize;
            }
            let error = io::Error::last_os_error();
            match error.kind() {
                io::ErrorKind::Interrupted => continue,
                io::ErrorKind::WouldBlock => return Ok(Vec::new()),
                _ => return Err(error.into()),
            }
        };
        let mut payload = &bytes[..length];
        let mut events = Vec::new();
        while !payload.is_empty() {
            let Some(header) = payload.get(..16) else {
                return Err(PyOSError::new_err("truncated inotify header"));
            };
            let wd = i32::from_ne_bytes(header[..4].try_into().unwrap());
            let mask = u32::from_ne_bytes(header[4..8].try_into().unwrap());
            let name_length = u32::from_ne_bytes(header[12..16].try_into().unwrap()) as usize;
            let Some(name) = payload[16..].get(..name_length) else {
                return Err(PyOSError::new_err("truncated inotify name"));
            };
            let end = name.iter().position(|b| *b == 0).unwrap_or(name.len());
            events.push((wd, mask, PyBytes::new(py, &name[..end]).unbind()));
            payload = &payload[16 + name_length..];
        }
        Ok(events)
    }
}
