package main

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setTestConfig(t *testing.T) {
	t.Helper()
	oldConfig, oldData, oldTZ := Config, MonData, ChecksTZ
	t.Cleanup(func() { Config, MonData, ChecksTZ = oldConfig, oldData, oldTZ })
	Config = Configuration{}
	Config.Checks.Interval = 60
	Config.Checks.Timeout = 2
	Config.Chart.MaxRttScale = 1000
	ChecksTZ = time.UTC
}

func setTestDB(t *testing.T) {
	t.Helper()
	setTestConfig(t)
	MonData = openTestSQLite(t, filepath.Join(t.TempDir(), "test.db"))
}

func request(t *testing.T, handler http.HandlerFunc, method string, query url.Values, body string, wantCode int) string {
	t.Helper()
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(method, "/?"+query.Encode(), strings.NewReader(body)))
	if w.Code != wantCode {
		t.Fatalf("got status %d, want %d: %s", w.Code, wantCode, w.Body)
	}
	return w.Body.String()
}

func TestChartEscapesHost(t *testing.T) {
	setTestDB(t)
	for _, host := range []string{"http://example.org/?a=1&b=2", "http://example.org/?<script>alert(1)</script>"} {
		noError(t, AddHost(host))
		chart := request(t, checksChart, "GET", url.Values{"host": {host}}, "", http.StatusOK)

		text := ""
		for d := xml.NewDecoder(strings.NewReader(chart)); ; {
			token, err := d.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			noError(t, err)
			switch token := token.(type) {
			case xml.StartElement:
				if token.Name.Local == "script" {
					t.Error("host added a script to the chart")
				}
			case xml.CharData:
				text += string(token)
			}
		}
		if !strings.Contains(text, "Host: "+host+" ") {
			t.Errorf("no host %q on the chart", host)
		}
	}
}

func TestLimitChartRange(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return now.AddDate(0, 0, n) }
	year := func(n int) time.Time { return now.AddDate(n, 0, 0) }
	for _, c := range []struct{ start, end, wantStart, wantEnd time.Time }{
		{day(-1), now, day(-1), now},
		{year(-5), now, year(-5), now},
		{year(-6), now, year(-5), now},
		{day(-1), year(5000), day(-1), now},
		{time.Time{}, year(5000), year(-5), now},
		// Next button can show dates in the future
		{day(1), day(2), day(1), day(2)},
		{day(1), year(5000), year(4995), year(5000)},
	} {
		got := limitChartRange(ChecksRequest{Start: c.start, End: c.end}, now)
		equal(t, got, ChecksRequest{Start: c.wantStart, End: c.wantEnd})
	}

	setTestDB(t)
	noError(t, AddHost("example.org"))
	start := time.Now()
	request(t, checksChart, "GET", url.Values{"host": {"example.org"}, "start": {"0"}, "end": {"200000000000"}}, "", http.StatusOK)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("chart took %v", d)
	}
}

func TestDynamicScale(t *testing.T) {
	setTestDB(t)
	noError(t, AddHost("example.org"))
	Config.Chart.DynamicRttScale = true
	now := time.Now().UTC().Truncate(time.Minute)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]ChecksData{{now.Add(-2 * time.Minute), int64(450 * time.Millisecond), true}})
	}))
	defer remote.Close()
	checkScale := func(want int) {
		t.Helper()
		chart := request(t, checksChart, "GET", url.Values{"host": {"example.org"}}, "", http.StatusOK)
		if !strings.Contains(chart, fmt.Sprintf("<text x=\"0\" y=\"33\">%d</text>", want)) {
			t.Errorf("scale is not %d", want)
		}
	}

	noError(t, MonData.SaveCheck("example.org", now, int64(20*time.Millisecond), true))
	noError(t, MonData.SaveCheck("example.org", now.Add(-time.Minute), int64(10*time.Second), false))
	checkScale(100)

	Config.Checks.UseRemoteChecks = true
	Config.Checks.RemoteChecksURLs = []string{remote.URL, "http://[bad"}
	checkScale(500)
}

func TestRemoteChecksCredentials(t *testing.T) {
	setTestConfig(t)
	Config.Listen.WebAuth.Enable = true
	Config.Listen.WebAuth.User = "user"
	Config.Listen.WebAuth.Password = "password"

	requests, gotAuth := 0, false
	server := func(redirect string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			_, _, gotAuth = r.BasicAuth()
			if redirect == "" {
				w.Write([]byte("[]"))
			} else {
				http.Redirect(w, r, redirect, http.StatusFound)
			}
		}))
		t.Cleanup(s.Close)
		return s
	}

	target := server("")
	_, err := GetRemoteChecks(target.URL, ChecksRequest{})
	noError(t, err)
	if !gotAuth {
		t.Error("credentials were not sent to the remote server")
	}

	otherHost := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	_, err = GetRemoteChecks(server(otherHost).URL, ChecksRequest{})
	noError(t, err)
	if gotAuth {
		t.Error("credentials were sent to another host")
	}

	requests = 0
	if _, err = GetRemoteChecks(server("/").URL, ChecksRequest{}); err == nil || requests > 10 {
		t.Errorf("redirect loop: %d requests, error %v", requests, err)
	}
}

func TestBackupFullTwice(t *testing.T) {
	setTestDB(t)
	for _, host := range []string{"a.org", "b.org"} {
		noError(t, AddHost(host))
		for i := 1; i <= 3; i++ {
			noError(t, MonData.SaveCheck(host, time.Unix(int64(i*60), 0), int64(i), true))
		}
	}
	backup := request(t, JsonBackupFullHandler, "GET", nil, "", http.StatusOK)
	noError(t, DeleteHost("b.org"))
	request(t, JsonBackupFullHandler, "POST", nil, backup, http.StatusOK)
	request(t, JsonBackupFullHandler, "POST", nil, backup, http.StatusOK)
	equal(t, request(t, JsonBackupFullHandler, "GET", nil, "", http.StatusOK), backup)
}

func TestMissingHost(t *testing.T) {
	setTestDB(t)
	host := url.Values{"host": {"example.org"}}
	request(t, JsonStateChangeParamsHandler, "POST", nil, `{"host":"example.org","threshold":1,"action":"x"}`, http.StatusBadRequest)
	request(t, JsonChecksHandler, "GET", host, "", http.StatusNotFound)
	request(t, JsonChecksLastHandler, "GET", host, "", http.StatusNotFound)

	noError(t, AddHost("example.org"))
	request(t, JsonStateChangeParamsHandler, "POST", nil, `{"host":"example.org","threshold":1,"action":"x"}`, http.StatusCreated)
	request(t, JsonChecksHandler, "GET", host, "", http.StatusOK)
	request(t, JsonChecksLastHandler, "GET", host, "", http.StatusNotFound)

	// Could be added before the rules were changed
	noError(t, MonData.AddHost("two words"))
	noError(t, DeleteHost("two words"))
}

func TestStateForgotten(t *testing.T) {
	setTestDB(t)
	notifications := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { notifications++ }))
	defer server.Close()
	const host = "example.org"
	add := func() {
		noError(t, AddHost(host))
		noError(t, MonData.AddHostStateChangeParams(host, 1, server.URL))
	}
	check := func(up bool, want int) {
		t.Helper()
		checkStateChange(host, 1, time.Now(), up)
		equal(t, notifications, want)
	}

	add()
	check(true, 0)
	check(false, 1)
	noError(t, DeleteHost(host))
	add()
	check(true, 1)

	noError(t, MonData.DeleteHostStateChangeParams(host))
	check(true, 1)
	noError(t, MonData.AddHostStateChangeParams(host, 1, server.URL))
	check(false, 1)
	noError(t, DeleteHost(host))
}

func TestCheckHostForm(t *testing.T) {
	setTestConfig(t)
	Config.Checks.AllowSingleChecks = true
	Config.Checks.HTTPMethod = "GET"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for host, want := range map[string]string{
		server.URL:              "<b>up</b>",
		server.URL + "/missing": "Response status: 404",
		"two words":             "Host not acceptable",
	} {
		page := request(t, IndexTemplateHandler, "GET", url.Values{"host": {host}}, "", http.StatusOK)
		if !strings.Contains(page, want) {
			t.Errorf("%s: no %q on the page", host, want)
		}
		if strings.Contains(page, "<b>down</b>") == strings.Contains(page, "<b>up</b>") {
			t.Errorf("%s: page should show either up or down", host)
		}
	}

	page := request(t, IndexTemplateHandler, "GET", nil, "", http.StatusOK)
	if strings.Contains(page, "Result") {
		t.Error("result is shown without a check")
	}
}
