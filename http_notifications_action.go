package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

func PrepareEventAction(host string, rtt int64, checkTime time.Time, up bool, action string) string {
	action = strings.ReplaceAll(action, "{HOST}", url.QueryEscape(host))
	action = strings.ReplaceAll(action, "{TIME}", url.QueryEscape(checkTime.In(ChecksTZ).String()))
	action = strings.ReplaceAll(action, "{TIMESTAMP}", strconv.FormatInt(checkTime.Unix(), 10))
	action = strings.ReplaceAll(action, "{RTT}", strconv.FormatInt(rtt, 10))
	var rttstr time.Duration = time.Duration(rtt) * time.Nanosecond
	action = strings.ReplaceAll(action, "{RTTSTR}", url.QueryEscape(rttstr.String()))
	if up {
		action = strings.ReplaceAll(action, "{STATE}", "up")
		action = strings.ReplaceAll(action, "{UP}", "true")
		action = strings.ReplaceAll(action, "{DOWN}", "false")
	} else {
		action = strings.ReplaceAll(action, "{STATE}", "down")
		action = strings.ReplaceAll(action, "{UP}", "false")
		action = strings.ReplaceAll(action, "{DOWN}", "true")
	}
	return action
}

// ErrNotificationNotSent means that the request never reached the server, so it can be sent again without notifying twice.
var ErrNotificationNotSent = errors.New("notification not sent")

// The action URL may contain access tokens, so neither the log nor the returned errors should include it. Only the domain is logged.
func EventHTTPNotify(host string, rtt int64, checkTime time.Time, up bool, action string) error {
	action = PrepareEventAction(host, rtt, checkTime, up, action)

	client := &http.Client{
		Timeout: time.Duration(30) * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}

	var err error
	var req *http.Request
	req, err = http.NewRequest("GET", action, nil)
	if err != nil {
		return errors.New("notification action is not a valid URL")
	}
	var connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	log.Printf("Sending notification to %s", req.URL.Host)

	var resp *http.Response
	resp, err = client.Do(req)
	if err != nil {
		//url.Error includes the full URL in its message
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		if !connected.Load() {
			return fmt.Errorf("%w to %s: %w", ErrNotificationNotSent, req.URL.Host, err)
		}
		return fmt.Errorf("notification to %s failed: %w", req.URL.Host, err)
	}

	err = resp.Body.Close()
	if err != nil {
		return err
	}

	if !(resp.StatusCode >= 200 && resp.StatusCode <= 399) {
		return fmt.Errorf("notification to %s failed: response status: %v", req.URL.Host, resp.StatusCode)
	}

	return nil
}
