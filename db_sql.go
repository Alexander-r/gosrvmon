package main

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const (
	DBTypeUnknown uint8 = iota
	DBTypePostgres
	DBTypeSQLite
)

// Connection parameters for SQLite:
//   - times are stored as unix seconds in UTC and converted back to time.Time for TIMESTAMP columns;
//   - database file can be opened by another program at the same time, so wait for it (busy timeout,
//     immediate transactions) and do not block it when it only reads (WAL).
const sqliteParams = "_time_integer_format=unix&_inttotime=1" +
	"&_busy_timeout=30000&_txlock=immediate&_journal_mode=WAL&_synchronous=NORMAL&_foreign_keys=1"

// Without shared cache every connection would have its own empty in-memory database.
const sqliteMemory = "file:gosrvmon?mode=memory&cache=shared"

// Checks for all hosts are saved at the same time. Without a limit every one of them opens its own connection
// and with many hosts PostgreSQL would refuse some of them (max_connections is 100 by default).
const postgresMaxOpenConns = 20

// SQLite has only one writer at a time, so more connections only add the cost of opening them and waiting for locks.
const sqliteMaxOpenConns = 1

type MonDBSQL struct {
	db     *sql.DB
	dbType uint8
}

// postgresConnStr quotes the values, as a password can contain spaces, quotes and backslashes.
// Empty values are skipped to use the defaults.
func postgresConnStr(cfg Configuration) string {
	var connStr strings.Builder
	escape := strings.NewReplacer(`\`, `\\`, `'`, `\'`)

	add := func(key string, value string) {
		if value == "" {
			return
		}
		connStr.WriteString(key)
		connStr.WriteString("='")
		connStr.WriteString(escape.Replace(value))
		connStr.WriteString("' ")
	}
	add("host", cfg.DB.Host)
	add("port", cfg.DB.Port)
	add("dbname", cfg.DB.Database)
	add("user", cfg.DB.User)
	add("password", cfg.DB.Password)
	add("sslmode", cfg.DB.SSLMode)
	connStr.WriteString("application_name=gosrvmon TimeZone=utc connect_timeout=120")

	return connStr.String()
}

func sqliteConnStr(cfg Configuration) string {
	database := cfg.DB.Database
	if database == "" || database == ":memory:" {
		database = sqliteMemory
	}
	if strings.Contains(database, "?") {
		return database + "&" + sqliteParams
	}
	return database + "?" + sqliteParams
}

func (d *MonDBSQL) Open(cfg Configuration) error {
	var err error

	if cfg.DB.Type == "postgres" {
		d.db, err = sql.Open("pgx", postgresConnStr(cfg))
		d.dbType = DBTypePostgres
	} else {
		d.db, err = sql.Open("sqlite", sqliteConnStr(cfg))
		d.dbType = DBTypeSQLite
	}

	if err != nil {
		return err
	}

	if d.dbType == DBTypeSQLite {
		d.db.SetMaxOpenConns(sqliteMaxOpenConns)
	} else {
		d.db.SetMaxOpenConns(postgresMaxOpenConns)
	}

	if err = d.db.Ping(); err != nil {
		return err
	}

	if d.dbType == DBTypeSQLite {
		return d.Init()
	}

	return nil
}

func (d *MonDBSQL) Close() error {
	err := d.db.Close()
	return err
}

func (d *MonDBSQL) Init() error {
	tx, err := d.db.Begin()

	if err != nil {
		return err
	}

	if d.dbType == DBTypePostgres {
		_, err = tx.Exec(`
CREATE TABLE public.hosts
(
  id SERIAL NOT NULL,
  host text NOT NULL,
  UNIQUE(id),
  CONSTRAINT hosts_host_pkey PRIMARY KEY (host)
);

CREATE TABLE public.checks
(
  host integer NOT NULL,
  check_time timestamp without time zone NOT NULL,
  rtt bigint NOT NULL,
  up boolean NOT NULL,
  CONSTRAINT checks_pkey PRIMARY KEY (host, check_time),
  CONSTRAINT checks_host_fkey FOREIGN KEY (host)
      REFERENCES public.hosts (id) MATCH SIMPLE
      ON UPDATE NO ACTION ON DELETE CASCADE
);

CREATE INDEX checks_check_time_idx
  ON public.checks
  USING brin
  (host, check_time);

CREATE TABLE public.notifications_params
(
  host integer NOT NULL,
  change_threshold bigint NOT NULL,
  action text NOT NULL,
  CONSTRAINT notifications_params_pkey PRIMARY KEY (host),
  CONSTRAINT notifications_params_host_fkey FOREIGN KEY (host)
      REFERENCES public.hosts (id) MATCH SIMPLE
      ON UPDATE NO ACTION ON DELETE CASCADE
);

CREATE INDEX notifications_params_host_idx
  ON public.notifications_params
  USING brin
  (host);
`)
	} else if d.dbType == DBTypeSQLite {
		//Runs on every start, so it should not fail if tables already exist
		_, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS hosts
(
  id INTEGER PRIMARY KEY,
  host TEXT NOT NULL UNIQUE
);

CREATE TABLE IF NOT EXISTS checks
(
  host INTEGER NOT NULL REFERENCES hosts (id) ON DELETE CASCADE,
  check_time TIMESTAMP NOT NULL,
  rtt INTEGER NOT NULL,
  up BOOLEAN NOT NULL,
  PRIMARY KEY (host, check_time)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS notifications_params
(
  host INTEGER PRIMARY KEY REFERENCES hosts (id) ON DELETE CASCADE,
  change_threshold INTEGER NOT NULL,
  action TEXT NOT NULL
);
`)
	}

	if err != nil {
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return nil
}

func (d *MonDBSQL) GetHostsList() (hosts []string, err error) {
	return GetHostsListCommon(d.db)
}

func (d *MonDBSQL) AddHost(newHost string) error {
	return AddHostCommon(d.db, newHost)
}

func (d *MonDBSQL) DeleteHost(newHost string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}

	{
		var stmt *sql.Stmt
		stmt, err = tx.Prepare("DELETE FROM notifications_params WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1);")
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		_, err = stmt.Exec(newHost)
		if err != nil {
			stmt.Close()
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		err = stmt.Close()
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}
	}

	{
		var stmt *sql.Stmt
		stmt, err = tx.Prepare("DELETE FROM checks WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1);")
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		_, err = stmt.Exec(newHost)
		if err != nil {
			stmt.Close()
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		err = stmt.Close()
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}
	}

	{
		var stmt *sql.Stmt
		stmt, err = tx.Prepare("DELETE FROM hosts WHERE host = $1;")
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		_, err = stmt.Exec(newHost)
		if err != nil {
			stmt.Close()
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		err = stmt.Close()
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return nil
}

func (d *MonDBSQL) CheckHostExists(newHost string) error {
	return CheckHostExistsCommon(d.db, newHost)
}

func (d *MonDBSQL) SaveCheck(host string, checkTime time.Time, rtt int64, up bool) error {
	var err error

	var tx *sql.Tx
	tx, err = d.db.Begin()
	if err != nil {
		return err
	}

	//Backup can be restored over existing checks
	var stmt *sql.Stmt
	stmt, err = tx.Prepare("INSERT INTO checks (host, check_time, rtt, up) SELECT id, $2, $3, $4 FROM hosts WHERE host = $1 LIMIT 1 ON CONFLICT (host, check_time) DO UPDATE SET rtt = excluded.rtt, up = excluded.up;")
	if err != nil {
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	_, err = stmt.Exec(host, checkTime.UTC(), rtt, up)
	if err != nil {
		stmt.Close()
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	err = stmt.Close()
	if err != nil {
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}
	return nil
}

func (d *MonDBSQL) GetChecksData(chkReq ChecksRequest) (cData []ChecksData, err error) {
	cData = make([]ChecksData, 0)
	var stmt *sql.Stmt
	stmt, err = d.db.Prepare("SELECT check_time, rtt, up FROM checks WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1) AND check_time >= $2 AND check_time <= $3;")
	if err != nil {
		return cData, err
	}
	defer stmt.Close()

	var rows *sql.Rows
	rows, err = stmt.Query(chkReq.Host, chkReq.Start.UTC(), chkReq.End.UTC())
	if err != nil {
		return cData, err
	}
	defer rows.Close()

	for rows.Next() {
		var tmpDat ChecksData
		err := rows.Scan(&tmpDat.Timestamp, &tmpDat.Rtt, &tmpDat.Up)
		if err != nil {
			return cData, err
		}
		cData = append(cData, tmpDat)
	}
	err = rows.Err()
	if err != nil {
		return cData, err
	}
	return cData, nil
}

func (d *MonDBSQL) GetLastCheckData(host string) (cData ChecksData, err error) {
	var stmt *sql.Stmt
	stmt, err = d.db.Prepare("SELECT check_time, rtt, up FROM checks WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1) ORDER BY check_time DESC LIMIT 1;")
	if err != nil {
		return cData, err
	}
	defer stmt.Close()

	row := stmt.QueryRow(host)
	err = row.Scan(&cData.Timestamp, &cData.Rtt, &cData.Up)
	if err != nil {
		return cData, err
	}
	return cData, nil
}

func (d *MonDBSQL) DeleteOldChecks(beforeTime time.Time) error {
	query := "DELETE FROM checks WHERE check_time < $1;"
	if d.dbType == DBTypeSQLite {
		//Same result, but allows SQLite to use (host, check_time) primary key instead of reading the whole table
		query = "DELETE FROM checks WHERE host IN (SELECT id FROM hosts) AND check_time < $1;"
	}
	return DeleteOldChecksCommon(d.db, query, beforeTime)
}

func (d *MonDBSQL) AddHostStateChangeParams(newHost string, newThreshold int64, newAction string) error {
	err := d.CheckHostExists(newHost)
	if err != nil {
		return err
	}

	var tx *sql.Tx
	tx, err = d.db.Begin()
	if err != nil {
		return err
	}

	{
		var stmt *sql.Stmt
		stmt, err = tx.Prepare("DELETE FROM notifications_params WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1);")
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		_, err = stmt.Exec(newHost)
		if err != nil {
			stmt.Close()
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		err = stmt.Close()
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}
	}

	{
		var stmt *sql.Stmt
		stmt, err = tx.Prepare("INSERT INTO notifications_params (host, change_threshold, action) SELECT id, $2, $3 FROM hosts WHERE host = $1 LIMIT 1;")
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		_, err = stmt.Exec(newHost, newThreshold, newAction)
		if err != nil {
			stmt.Close()
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}

		err = stmt.Close()
		if err != nil {
			e := tx.Rollback()
			if e != nil {
				return e
			}
			return err
		}
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return nil
}

func (d *MonDBSQL) GetHostStateChangeParams(host string) (p StateChangeParams, err error) {
	var stmt *sql.Stmt
	stmt, err = d.db.Prepare("SELECT change_threshold, action FROM notifications_params WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1);")
	if err != nil {
		return p, err
	}
	defer stmt.Close()

	row := stmt.QueryRow(host)
	err = row.Scan(&p.ChangeThreshold, &p.Action)
	p.Host = host
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNoHostInDB
		}
		return p, err
	}
	return p, nil
}

func (d *MonDBSQL) GetHostStateChangeParamsList() (p []StateChangeParams, err error) {
	p = make([]StateChangeParams, 0)
	var stmt *sql.Stmt
	stmt, err = d.db.Prepare("SELECT hosts.host, notifications_params.change_threshold, notifications_params.action FROM hosts, notifications_params WHERE hosts.id = notifications_params.host;")
	if err != nil {
		return p, err
	}
	defer stmt.Close()
	var rows *sql.Rows
	rows, err = stmt.Query()
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var s StateChangeParams
		err = rows.Scan(&s.Host, &s.ChangeThreshold, &s.Action)
		if err != nil {
			return p, err
		}
		p = append(p, s)
	}
	err = rows.Err()
	if err != nil {
		return p, err
	}
	return p, nil
}

func (d *MonDBSQL) DeleteHostStateChangeParams(newHost string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	var stmt *sql.Stmt
	stmt, err = tx.Prepare("DELETE FROM notifications_params WHERE host IN (SELECT id FROM hosts WHERE host = $1 LIMIT 1);")
	if err != nil {
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	_, err = stmt.Exec(newHost)
	if err != nil {
		stmt.Close()
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	err = stmt.Close()
	if err != nil {
		e := tx.Rollback()
		if e != nil {
			return e
		}
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return nil
}
