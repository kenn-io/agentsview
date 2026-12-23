//! Decides whether the desktop shell may check for updates on its own. Checks
//! the user starts from the menu never consult this.
use super::resolve_home_dir_from_lookup;
use serde::Deserialize;
use std::ffi::{OsStr, OsString};
use std::io;
use std::path::{Path, PathBuf};

#[derive(Default, Deserialize)]
struct UpdateConfig {
    #[serde(default)]
    disable_update_check: bool,
}

/// `AGENTSVIEW_DESKTOP_AUTOUPDATE` wins when set. Otherwise the daemon's
/// config.toml, located through `daemon_env`, decides.
pub(super) fn enabled(
    desktop_override: Option<&str>,
    daemon_env: Vec<(OsString, OsString)>,
) -> bool {
    if let Some(value) = desktop_override.filter(|v| !v.is_empty()) {
        return value != "0";
    }
    let lookup = |key: &str| {
        daemon_env
            .iter()
            .find(|(k, v)| k == key && !v.is_empty())
            .map(|(_, v)| v.clone())
    };
    let Some(dir) = data_dir(lookup) else {
        return true;
    };
    match read_config(&dir) {
        Ok(config) => !config.disable_update_check,
        Err(err) => {
            // The file may hold an opt-out, so do not contact the network.
            eprintln!("[agentsview] skipping automatic update check: config.toml: {err}");
            false
        }
    }
}

/// Mirrors ResolveDataDir in internal/config/config.go.
fn data_dir(lookup: impl Fn(&str) -> Option<OsString>) -> Option<PathBuf> {
    let home = || resolve_home_dir_from_lookup(&lookup, cfg!(target_os = "windows"));
    let configured = lookup("AGENTSVIEW_DATA_DIR").or_else(|| lookup("AGENT_VIEWER_DATA_DIR"));
    let Some(dir) = configured.map(PathBuf::from) else {
        return Some(home()?.join(".agentsview"));
    };
    match dir.strip_prefix(OsStr::new("~")) {
        Ok(rest) => Some(home()?.join(rest)),
        Err(_) => Some(dir),
    }
}

fn read_config(dir: &Path) -> io::Result<UpdateConfig> {
    match std::fs::read_to_string(dir.join("config.toml")) {
        Ok(content) => toml::from_str(&content).map_err(io::Error::other),
        Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(UpdateConfig::default()),
        Err(err) => Err(err),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn home_with_config(content: &str) -> tempfile::TempDir {
        let home = tempfile::tempdir().unwrap();
        write_config(&home.path().join(".agentsview"), content);
        home
    }

    fn write_config(dir: &Path, content: &str) {
        std::fs::create_dir_all(dir).unwrap();
        std::fs::write(dir.join("config.toml"), content).unwrap();
    }

    fn env(home: &Path, extra: &[(&str, &OsStr)]) -> Vec<(OsString, OsString)> {
        let mut env = vec![
            ("HOME".into(), home.into()),
            ("USERPROFILE".into(), home.into()),
        ];
        env.extend(extra.iter().map(|(k, v)| (k.into(), v.into())));
        env
    }

    #[test]
    fn config_controls_automatic_checks() {
        for (content, want) in [
            ("disable_update_check = true\n", false),
            ("disable_update_check = false\n", true),
            ("port = 8080\n[proxy]\nmode = \"caddy\"\n", true),
            ("disable_update_check = \"true\"\n", false),
            ("disable_update_check = \n", false),
        ] {
            let home = home_with_config(content);
            assert_eq!(enabled(None, env(home.path(), &[])), want, "{content:?}");
        }
        let empty = tempfile::tempdir().unwrap();
        assert!(enabled(None, env(empty.path(), &[])));
    }

    #[test]
    fn environment_takes_precedence_over_config() {
        for (disabled, desktop_override, want) in [
            (false, "0", false),
            (true, "0", false),
            (true, "1", true),
            (true, "", false),
        ] {
            let home = home_with_config(&format!("disable_update_check = {disabled}\n"));
            assert_eq!(
                enabled(Some(desktop_override), env(home.path(), &[])),
                want,
                "config {disabled}, override {desktop_override:?}"
            );
        }
    }

    #[test]
    fn config_is_read_from_the_daemon_data_directory() {
        let home = home_with_config("disable_update_check = false\n");
        let custom = home.path().join("custom");
        write_config(&custom, "disable_update_check = true\n");
        let default_dir = home.path().join(".agentsview");
        let absolute = custom.as_os_str();
        let tilde = OsStr::new("~/custom");
        for extra in [
            vec![("AGENTSVIEW_DATA_DIR", absolute)],
            vec![("AGENTSVIEW_DATA_DIR", tilde)],
            vec![("AGENT_VIEWER_DATA_DIR", absolute)],
            vec![
                ("AGENTSVIEW_DATA_DIR", absolute),
                ("AGENT_VIEWER_DATA_DIR", default_dir.as_os_str()),
            ],
        ] {
            assert!(!enabled(None, env(home.path(), &extra)), "{extra:?}");
        }
    }
}
