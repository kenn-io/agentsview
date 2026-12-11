#![cfg(target_os = "linux")]

use std::ffi::OsString;
use std::os::unix::ffi::OsStringExt;
use std::os::unix::fs::PermissionsExt;
use std::process::Command;

#[test]
fn chrome_host_execs_sibling_with_non_utf8_socket() {
    let dir = tempfile::tempdir().unwrap();
    let exe = dir.path().join("agentsview-desktop");
    std::fs::copy(env!("CARGO_BIN_EXE_agentsview-desktop"), &exe).unwrap();
    let stub = dir.path().join("agentsview");
    std::fs::write(&stub, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$0.args\"\n").unwrap();
    std::fs::set_permissions(&stub, std::fs::Permissions::from_mode(0o700)).unwrap();
    let socket = OsString::from_vec(b"/run/user/caf\xe9/agentsview.sock".to_vec());

    let status = Command::new(&exe)
        .env_remove("DISPLAY")
        .env_remove("WAYLAND_DISPLAY")
        .args(["chrome-host", "--socket"])
        .arg(&socket)
        .status()
        .unwrap();

    let actual = std::fs::read(stub.with_extension("args")).expect("chrome host did not reach sibling");
    assert!(status.success());
    let mut want = b"chrome-host\n--socket\n".to_vec();
    want.extend(socket.into_vec());
    want.push(b'\n');
    assert_eq!(actual, want);
}
