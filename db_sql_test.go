package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// JSON with the same fields as DB in configuration. Tests create and drop a separate database on this server.
const testPostgresEnv = "GOSRVMON_TEST_POSTGRES"

func TestSQLite(t *testing.T) {
	testMonDBSQL(t, func(t *testing.T) *MonDBSQL {
		return openTestSQLite(t, filepath.Join(t.TempDir(), "test.db"))
	})
}

func TestSQLiteMemory(t *testing.T) {
	for name, path := range map[string]string{"Empty": "", "Memory": ":memory:"} {
		t.Run(name, func(t *testing.T) {
			testMonDBSQL(t, func(t *testing.T) *MonDBSQL {
				d := openTestSQLite(t, path)
				// Database is shared by name, so it should be gone after the previous test
				hosts, err := d.GetHostsList()
				noError(t, err)
				equal(t, len(hosts), 0)
				return d
			})
		})
	}
}

func TestPostgres(t *testing.T) {
	env := os.Getenv(testPostgresEnv)
	if env == "" {
		t.Skip(testPostgresEnv + " is not set")
	}
	var cfg Configuration
	noError(t, json.Unmarshal([]byte(env), &cfg.DB))
	cfg.DB.Type = "postgres"
	if cfg.DB.SSLMode == "" {
		cfg.DB.SSLMode = "disable"
	}

	admin := &MonDBSQL{}
	noError(t, admin.Open(cfg))
	t.Cleanup(func() { admin.Close() })

	testMonDBSQL(t, func(t *testing.T) *MonDBSQL {
		testCfg := cfg
		testCfg.DB.Database = fmt.Sprintf("gosrvmon_test_%d", time.Now().UnixNano())
		_, err := admin.db.Exec("CREATE DATABASE " + testCfg.DB.Database)
		noError(t, err)
		t.Cleanup(func() {
			_, err := admin.db.Exec("DROP DATABASE " + testCfg.DB.Database)
			noError(t, err)
		})

		d := &MonDBSQL{}
		noError(t, d.Open(testCfg))
		t.Cleanup(func() { d.Close() })
		noError(t, d.Init())
		return d
	})
}

func testMonDBSQL(t *testing.T, open func(t *testing.T) *MonDBSQL) {
	const host = "http://[::1]:80/x?y='z'"
	start := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	minute := func(i int) time.Time { return start.Add(time.Duration(i) * time.Minute) }
	all := ChecksRequest{Host: host, Start: minTime, End: maxTime}

	// Adds host with 5 checks, one per minute
	openWithChecks := func(t *testing.T) *MonDBSQL {
		d := open(t)
		noError(t, d.AddHost(host))
		for i := 0; i < 5; i++ {
			noError(t, d.SaveCheck(host, minute(i), int64(i)*int64(10*time.Second), i%2 == 0))
		}
		return d
	}
	checkTimes := func(t *testing.T, d *MonDBSQL, req ChecksRequest) (times []time.Time) {
		t.Helper()
		data, err := d.GetChecksData(req)
		noError(t, err)
		for _, c := range data {
			times = append(times, c.Timestamp)
		}
		slices.SortFunc(times, time.Time.Compare)
		return times
	}

	t.Run("Hosts", func(t *testing.T) {
		d := open(t)
		noError(t, d.AddHost(host))
		noError(t, d.AddHost("пример.рф"))
		if err := d.AddHost(host); err == nil {
			t.Error("the same host was added twice")
		}
		hosts, err := d.GetHostsList()
		noError(t, err)
		slices.Sort(hosts)
		equal(t, hosts, []string{host, "пример.рф"})
		noError(t, d.CheckHostExists(host))
		if err := d.CheckHostExists("missing"); !errors.Is(err, ErrNoHostInDB) {
			t.Errorf("got %v, want ErrNoHostInDB", err)
		}
	})

	t.Run("Checks", func(t *testing.T) {
		d := openWithChecks(t)
		data, err := d.GetChecksData(ChecksRequest{Host: host, Start: minute(3), End: minute(3)})
		noError(t, err)
		// Charts use time as a map key, so it should be exactly the same, including the time zone
		equal(t, data, []ChecksData{{Timestamp: minute(3), Rtt: int64(30 * time.Second), Up: false}})

		last, err := d.GetLastCheckData(host)
		noError(t, err)
		equal(t, last, ChecksData{Timestamp: minute(4), Rtt: int64(40 * time.Second), Up: true})

		equal(t, checkTimes(t, d, ChecksRequest{Host: host, Start: minute(1), End: minute(3)}),
			[]time.Time{minute(1), minute(2), minute(3)})
		equal(t, len(checkTimes(t, d, all)), 5)

		// The same time again replaces the check
		noError(t, d.SaveCheck(host, minute(4), 1, false))
		last, err = d.GetLastCheckData(host)
		noError(t, err)
		equal(t, last, ChecksData{Timestamp: minute(4), Rtt: 1, Up: false})
		equal(t, len(checkTimes(t, d, all)), 5)
	})

	t.Run("NoChecks", func(t *testing.T) {
		d := open(t)
		noError(t, d.AddHost(host))
		equal(t, len(checkTimes(t, d, all)), 0)
		if _, err := d.GetLastCheckData(host); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("got %v, want ErrNoRows", err)
		}
	})

	for name, offset := range map[string]int{"East": 9, "West": -5} {
		zone := time.FixedZone(name, offset*60*60)

		t.Run("TimeZone"+name, func(t *testing.T) {
			d := openWithChecks(t)
			noError(t, d.SaveCheck(host, minute(5).In(zone), 1, true))
			equal(t, checkTimes(t, d, ChecksRequest{Host: host, Start: minute(4).In(zone), End: minute(5).In(zone)}),
				[]time.Time{minute(4), minute(5)})
		})

		t.Run("Retention"+name, func(t *testing.T) {
			d := openWithChecks(t)
			noError(t, d.DeleteOldChecks(minute(2).In(zone)))
			equal(t, checkTimes(t, d, all), []time.Time{minute(2), minute(3), minute(4)})
		})
	}

	t.Run("Notifications", func(t *testing.T) {
		d := open(t)
		noError(t, d.AddHost(host))
		if _, err := d.GetHostStateChangeParams(host); !errors.Is(err, ErrNoHostInDB) {
			t.Errorf("got %v, want ErrNoHostInDB", err)
		}

		want := StateChangeParams{Host: host, ChangeThreshold: 4, Action: "https://example.org/?t={HOST}&é='"}
		noError(t, d.AddHostStateChangeParams(host, 3, "old"))
		noError(t, d.AddHostStateChangeParams(host, want.ChangeThreshold, want.Action))
		p, err := d.GetHostStateChangeParams(host)
		noError(t, err)
		equal(t, p, want)
		list, err := d.GetHostStateChangeParamsList()
		noError(t, err)
		equal(t, list, []StateChangeParams{want})

		if err := d.AddHostStateChangeParams("missing", 1, "x"); !errors.Is(err, ErrNoHostInDB) {
			t.Errorf("got %v, want ErrNoHostInDB", err)
		}

		noError(t, d.DeleteHostStateChangeParams(host))
		list, err = d.GetHostStateChangeParamsList()
		noError(t, err)
		equal(t, list, []StateChangeParams{})
	})

	t.Run("DeleteHost", func(t *testing.T) {
		d := openWithChecks(t)
		noError(t, d.AddHostStateChangeParams(host, 1, "x"))
		noError(t, d.DeleteHost(host))
		if err := d.CheckHostExists(host); !errors.Is(err, ErrNoHostInDB) {
			t.Errorf("got %v, want ErrNoHostInDB", err)
		}

		noError(t, d.AddHost(host))
		equal(t, len(checkTimes(t, d, all)), 0)
		list, err := d.GetHostStateChangeParamsList()
		noError(t, err)
		equal(t, list, []StateChangeParams{})
	})

	// checkTick saves checks for all hosts at the same time
	t.Run("Concurrent", func(t *testing.T) {
		const hosts = 300
		d := open(t)
		for i := 0; i < hosts; i++ {
			noError(t, d.AddHost(fmt.Sprintf("host%d", i)))
		}

		var wg sync.WaitGroup
		errs := make(chan error, hosts*3)
		for i := 0; i < hosts; i++ {
			name := fmt.Sprintf("host%d", i)
			wg.Add(3)
			go func() { defer wg.Done(); errs <- d.SaveCheck(name, minute(0), 1, true) }()
			go func() { defer wg.Done(); errs <- d.SaveCheck(name, minute(1), 1, true) }()
			go func() { defer wg.Done(); errs <- d.CheckHostExists(name) }()
		}
		wg.Wait()
		close(errs)
		failed := 0
		for err := range errs {
			if err != nil {
				failed++
				if failed == 1 {
					t.Errorf("first error: %v", err)
				}
			}
		}
		equal(t, failed, 0)

		var saved int
		noError(t, d.db.QueryRow("SELECT count(*) FROM checks").Scan(&saved))
		equal(t, saved, hosts*2)
	})
}

func TestSQLiteReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "with space.db")
	d := openTestSQLite(t, path)
	noError(t, d.AddHost("example.org"))
	noError(t, d.Init())
	noError(t, d.Close())

	d = openTestSQLite(t, path)
	noError(t, d.CheckHostExists("example.org"))
}

// Bolt used to be the default, so its file can be opened as SQLite if there is no type in configuration
func TestSQLiteKeepsBoltFile(t *testing.T) {
	var cfg Configuration
	cfg.DB.Database = filepath.Join(t.TempDir(), "bolt.db")
	b := &MonDBBolt{}
	noError(t, b.Open(cfg))
	noError(t, b.AddHost("example.org"))
	noError(t, b.Close())
	before, err := os.ReadFile(cfg.DB.Database)
	noError(t, err)

	cfg.DB.Type = "sqlite"
	d := &MonDBSQL{}
	if err := d.Open(cfg); err == nil {
		t.Error("Bolt file was opened as SQLite")
	}
	d.Close()

	after, err := os.ReadFile(cfg.DB.Database)
	noError(t, err)
	if !slices.Equal(before, after) {
		t.Error("Bolt file was changed")
	}
}

func TestPostgresConnStr(t *testing.T) {
	for _, password := range []string{"simple", "with space", `quo'te`, `back\slash`, `end\`, `' host=other \'`, "a=b", "пароль"} {
		var cfg Configuration
		cfg.DB.Host = "db.example.org"
		cfg.DB.Port = "5433"
		cfg.DB.User = "some user"
		cfg.DB.Password = password
		cfg.DB.Database = "mon"
		c, err := pgx.ParseConfig(postgresConnStr(cfg))
		if err != nil {
			t.Errorf("password %q: %v", password, err)
			continue
		}
		equal(t, []string{c.Host, fmt.Sprint(c.Port), c.User, c.Password, c.Database},
			[]string{"db.example.org", "5433", "some user", password, "mon"})
		equal(t, c.RuntimeParams, map[string]string{"application_name": "gosrvmon", "TimeZone": "utc"})
	}

	for mode, encrypted := range map[string]bool{"disable": false, "require": true, "verify-ca": true, "verify-full": true} {
		var cfg Configuration
		cfg.DB.Host = "db.example.org"
		cfg.DB.SSLMode = mode
		c, err := pgx.ParseConfig(postgresConnStr(cfg))
		noError(t, err)
		equal(t, c.TLSConfig != nil, encrypted)
		equal(t, len(c.Fallbacks), 0)
	}
	var wrong Configuration
	wrong.DB.Host = "db.example.org"
	wrong.DB.SSLMode = "wrong"
	if _, err := pgx.ParseConfig(postgresConnStr(wrong)); err == nil {
		t.Error("wrong SSLMode was accepted")
	}

	// Empty value should not take the next parameter as its value
	var cfg Configuration
	cfg.DB.Host = "db.example.org"
	cfg.DB.User = "mon"
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("PGPASSWORD", "")
	c, err := pgx.ParseConfig(postgresConnStr(cfg))
	noError(t, err)
	equal(t, c.Password, "")
}

func TestDBTypeNames(t *testing.T) {
	oldConfig, oldConfigStr := Config, *configStr
	t.Cleanup(func() { Config, *configStr = oldConfig, oldConfigStr })

	check := func(name string, database string, want string) {
		t.Helper()
		Config = Configuration{}
		*configStr = fmt.Sprintf(`{"DB":{"Type":%q,"Database":%q}}`, name, database)
		noError(t, loadConfiguration())
		if Config.DB.Type != want {
			t.Errorf("type %q, database %q: got %q, want %q", name, database, Config.DB.Type, want)
		}
	}
	for name, want := range map[string]string{
		"pg": "postgres", "pq": "postgres", "postgresql": "postgres", "postgres": "postgres",
		"": "sqlite", "sqlite3": "sqlite", "sqlite": "sqlite",
		"bolt": "bolt", "bbolt": "bolt", "ql": "ql",
	} {
		check(name, "x", want)
	}
	// In-memory database
	check("", "", "sqlite")
	check("bolt", "", "sqlite")
	check("ql", "", "ql")
}

func openTestSQLite(t *testing.T, path string) *MonDBSQL {
	t.Helper()
	var cfg Configuration
	cfg.DB.Type = "sqlite"
	cfg.DB.Database = path
	d := &MonDBSQL{}
	noError(t, d.Open(cfg))
	t.Cleanup(func() { d.Close() })
	return d
}

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, got any, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("\n got: %v\nwant: %v", got, want)
	}
}
