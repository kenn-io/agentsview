#![cfg(target_os = "linux")]

use std::ffi::OsString;
use std::os::unix::ffi::OsStringExt;
use std::os::unix::fs::PermissionsExt;
use std::process::Command;

fn copy_desktop(dir: &std::path::Path) -> std::path::PathBuf {
    let exe = dir.join("agentsview-desktop");
    std::fs::copy(env!("CARGO_BIN_EXE_agentsview-desktop"), &exe).unwrap();
    exe
}

#[test]
fn chrome_host_execs_sibling_with_non_utf8_socket() {
    let dir = tempfile::tempdir().unwrap();
    let exe = copy_desktop(dir.path());
    let out = dir.path().join("args");
    let stub = dir.path().join("agentsview");
    std::fs::write(&stub, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$0.args\"\n").unwrap();
    std::fs::set_permissions(&stub, std::fs::Permissions::from_mode(0o700)).unwrap();
    let socket = OsString::from_vec(b"/run/user/caf\xe9/agentsview.sock".to_vec());

    let status = Command::new(&exe)
        .args(["chrome-host", "--socket"])
        .arg(&socket)
        .status()
        .unwrap();

    assert!(status.success());
    let mut want = b"chrome-host\n--socket\n".to_vec();
    want.extend(socket.into_vec());
    want.push(b'\n');
    assert_eq!(std::fs::read(out.with_file_name("agentsview.args")).unwrap(), want);
}

#[test]
fn chrome_host_without_sibling_exits_1() {
    let dir = tempfile::tempdir().unwrap();
    let exe = copy_desktop(dir.path());
    let output = Command::new(&exe).arg("chrome-host").output().unwrap();
    assert_eq!(output.status.code(), Some(1));
    assert!(String::from_utf8_lossy(&output.stderr).contains("chrome-host exec failed"));
}
