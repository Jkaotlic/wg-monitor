package main

const nativeStateDBPath = "/var/lib/wg-monitor/state.db"

func sqliteCommand(path, query string, readonly bool) string {
	command := "/usr/bin/sqlite3 -batch -bail -init /dev/null -cmd '.timeout 5000'"
	if readonly {
		command += " -readonly"
	}
	return command + " " + shellSingleQuote(path) + " " + shellSingleQuote(query)
}

// For the systemd backend, a root SSH session uses the service account so
// SQLite opens and creates WAL sidecars with the same permissions as the backend.
func nativeSQLiteCommand(query string, readonly bool) string {
	path := nativeStateDBPath
	if !readonly {
		path = "file:" + path + "?mode=rw" // Updates require an existing DB.
	}
	command := sqliteCommand(path, query, readonly)
	return `if [ "$(id -u)" -eq 0 ]; then /usr/sbin/runuser -u wgmonitor -- ` + command + "; else " + command + "; fi"
}
