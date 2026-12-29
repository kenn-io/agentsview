//! Desktop settings outlive the WebView's loopback port. Keep frequent UI
//! updates separate so they cannot overwrite a connection or its token.
use super::{tighten_desktop_log_dir_permissions, tighten_desktop_log_file_permissions};
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use std::collections::BTreeMap;
use std::fs;
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use tauri::{AppHandle, Manager};

const REMOTE: &str = "remote-settings.json";
const PREFERENCES: &str = "ui-preferences.json";
type Preferences = BTreeMap<String, String>;

// An empty URL means the user explicitly disconnected. Only a missing file
// lets the web app migrate a choice saved by an older version.
#[derive(Debug, PartialEq, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct RemoteSelection {
    server_url: String,
    token: String,
}

fn config_dir(handle: &AppHandle) -> Result<PathBuf, String> {
    handle
        .path()
        .app_config_dir()
        .map_err(|err| err.to_string())
}

fn read<T: DeserializeOwned>(dir: &Path, name: &str) -> io::Result<Option<T>> {
    let bytes = match fs::read(dir.join(name)) {
        Ok(bytes) => bytes,
        Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(None),
        Err(err) => return Err(err),
    };
    serde_json::from_slice(&bytes)
        .map(Some)
        .map_err(|err| io::Error::new(io::ErrorKind::InvalidData, err))
}

fn saved_theme(dir: &Path) -> Option<String> {
    let mut preferences = read::<Preferences>(dir, PREFERENCES).ok()??;
    preferences
        .remove("theme")
        .filter(|mode| matches!(mode.as_str(), "dark" | "light" | "system"))
}

pub(super) fn startup_theme(handle: &AppHandle) -> Option<String> {
    saved_theme(&config_dir(handle).ok()?)
}

fn write(dir: &Path, name: &str, value: &impl Serialize) -> io::Result<()> {
    fs::create_dir_all(dir)?;
    tighten_desktop_log_dir_permissions(dir)?;
    let mut temp = tempfile::NamedTempFile::new_in(dir)?;
    tighten_desktop_log_file_permissions(temp.as_file())?;
    temp.write_all(&serde_json::to_vec(value).map_err(io::Error::other)?)?;
    temp.as_file().sync_all()?;
    temp.persist(dir.join(name)).map_err(|err| err.error)?;
    Ok(())
}

fn save_remote(dir: &Path, mut selection: RemoteSelection) -> io::Result<()> {
    if selection.server_url.trim().is_empty() {
        selection.server_url.clear();
        selection.token.clear();
    }
    write(dir, REMOTE, &selection)
}

#[tauri::command]
pub(super) async fn read_remote_selection(
    handle: AppHandle,
) -> Result<Option<RemoteSelection>, String> {
    read(&config_dir(&handle)?, REMOTE).map_err(|err| err.to_string())
}

#[tauri::command]
pub(super) async fn persist_remote_selection(
    handle: AppHandle,
    selection: RemoteSelection,
) -> Result<(), String> {
    save_remote(&config_dir(&handle)?, selection).map_err(|err| err.to_string())
}

#[tauri::command]
pub(super) async fn read_desktop_preferences(
    handle: AppHandle,
) -> Result<Option<Preferences>, String> {
    read(&config_dir(&handle)?, PREFERENCES).map_err(|err| err.to_string())
}

#[tauri::command]
pub(super) async fn persist_desktop_preferences(
    handle: AppHandle,
    preferences: Preferences,
) -> Result<(), String> {
    write(&config_dir(&handle)?, PREFERENCES, &preferences).map_err(|err| err.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn selection(server_url: &str, token: &str) -> RemoteSelection {
        RemoteSelection {
            server_url: server_url.into(),
            token: token.into(),
        }
    }

    #[test]
    fn saved_theme_accepts_only_known_modes() {
        let dir = tempfile::tempdir().unwrap();
        assert_eq!(saved_theme(dir.path()), None);
        for (contents, expected) in [
            (r#"{"theme":"dark"}"#, Some("dark")),
            (r#"{"theme":"light"}"#, Some("light")),
            (r#"{"theme":"system"}"#, Some("system")),
            (r#"{"theme":"unknown"}"#, None),
            ("{}", None),
            ("not json", None),
        ] {
            fs::write(dir.path().join(PREFERENCES), contents).unwrap();
            assert_eq!(saved_theme(dir.path()).as_deref(), expected, "{contents}");
        }
    }

    #[test]
    fn only_a_missing_file_permits_migration() {
        let dir = tempfile::tempdir().unwrap();
        let read_remote = || read::<RemoteSelection>(dir.path(), REMOTE);
        assert_eq!(read_remote().unwrap(), None);
        fs::write(dir.path().join(REMOTE), "not json").unwrap();
        assert_eq!(
            read_remote().unwrap_err().kind(),
            io::ErrorKind::InvalidData
        );
    }

    #[test]
    fn preferences_and_disconnect_replace_only_their_own_record() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().join("config");
        let url = "https://remote.example.test/archive";
        let token = "token \"quoted\" \\ </script>";
        save_remote(&dir, selection(url, token)).unwrap();
        let prefs = Preferences::from([("theme".into(), "dark".into())]);
        write(&dir, PREFERENCES, &prefs).unwrap();
        assert_eq!(read(&dir, REMOTE).unwrap(), Some(selection(url, token)));
        save_remote(&dir, selection("  ", "stale")).unwrap();
        assert_eq!(read(&dir, REMOTE).unwrap(), Some(selection("", "")));
        assert_eq!(read(&dir, PREFERENCES).unwrap(), Some(prefs));
        assert_eq!(fs::read_dir(&dir).unwrap().count(), 2);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = |path: &Path| fs::metadata(path).unwrap().permissions().mode() & 0o777;
            assert_eq!(mode(&dir), 0o700);
            assert_eq!(mode(&dir.join(REMOTE)), 0o600);
            assert_eq!(mode(&dir.join(PREFERENCES)), 0o600);
        }
    }
}
