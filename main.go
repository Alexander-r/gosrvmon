package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	//Docker image has no time zone data
	_ "time/tzdata"
)

var MonData MonDB

type CheckType int32

const (
	checkInvalid CheckType = -1
	checkIcmp    CheckType = 0
	checkHttp    CheckType = 1
	checkTcp     CheckType = 2
)

var (
	configPath = flag.String("config", "", "Config path")
	configStr  = flag.String("confstr", "", "Pass config as a string")
	checkHost  = flag.String("check", "", "Check single host")
	initDB     = flag.Bool("init", false, "Init DB")
)

var wg sync.WaitGroup

var doProcess atomic.Bool
var serverFailed atomic.Bool

var hostnameRegex = regexp.MustCompile(`^([[:alnum:]_]([[:alnum:]_\-]{0,61}[[:alnum:]_])?\.)*[[:alnum:]_]([[:alnum:]_\-]{0,61}[[:alnum:]_])?\.?$`)

var ChecksTZ *time.Location

func isHostOrIP(host string) bool {
	if len(host) > 256 {
		return false
	}
	//IPv6 address can have a zone
	_, err := netip.ParseAddr(host)
	return err == nil || hostnameRegex.MatchString(host)
}

func getCheckType(host string) CheckType {
	if len(host) == 0 {
		return checkInvalid
	}
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		u, err := url.ParseRequestURI(host)
		if err != nil || u.Host == "" {
			return checkInvalid
		} else {
			return checkHttp
		}
	}
	var h []string
	if strings.HasPrefix(host, "[") {
		h = strings.Split(host[1:], "]:")
	} else {
		h = strings.Split(host, ":")
	}
	if len(h) == 2 {
		if isHostOrIP(h[0]) {
			if i, err := strconv.ParseInt(h[1], 10, 32); err == nil {
				if i > 0 && i <= 65535 {
					return checkTcp
				}
			}
		}
		return checkInvalid
	}
	if isHostOrIP(host) {
		return checkIcmp
	}
	return checkInvalid
}

func doCheck(host string, checkTime time.Time) {
	defer wg.Done()

	var rtt int64
	var up bool
	var err error

	checkType := getCheckType(host)

	switch checkType {
	case checkIcmp:
		rtt, up, err = PingCheck(host)
	case checkHttp:
		rtt, up, err = HttpCheck(host, Config.Checks.HTTPMethod)
	case checkTcp:
		rtt, up, err = TcpCheck(host)
	default:
		log.Println("[ERROR] Unknown checkType")
		return
	}

	if ctx.Err() != nil {
		//Check was interrupted by shutdown, so the result is not valid
		return
	}
	if err != nil {
		up = false
	}
	wg.Go(func() { checkStateChange(host, rtt, checkTime, up) })
	err = MonData.SaveCheck(host, checkTime, rtt, up)
	if err != nil {
		log.Printf("[ERROR] %v", err)
	}
}

func checkTick(t time.Time) {
	if !doProcess.Load() {
		return
	}
	hosts, err := MonData.GetHostsList()
	if err != nil {
		log.Printf("[ERROR] %v", err)
		return
	}
	for _, host := range hosts {
		wg.Add(1)
		go doCheck(host, t)
	}
}

func doSingleCheck(host string) (bool, time.Duration, error) {
	var rtt int64
	var up bool
	var err error

	checkType := getCheckType(host)

	switch checkType {
	case checkIcmp:
		rtt, up, err = PingCheck(host)
	case checkHttp:
		rtt, up, err = HttpCheck(host, Config.Checks.HTTPMethod)
	case checkTcp:
		rtt, up, err = TcpCheck(host)
	default:
		err = errors.New("Host not acceptable")
	}

	rttDuration := time.Duration(rtt)

	return up, rttDuration, err
}

var ctx, ctxCancel = context.WithCancel(context.Background())
var shutdownChan = make(chan struct{})

func Wait(duration time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-shutdownChan:
		return
	case <-time.After(duration):
		return
	}
}

// nextTick returns the time of the next check. If the clock was adjusted then it can be the same as the last one.
func nextTick(now time.Time, last time.Time, interval time.Duration) time.Time {
	next := now.Truncate(interval).Add(interval)
	if next.Equal(last) {
		next = next.Add(interval)
	}
	return next
}

// Time for running checks and notifications to finish on shutdown
const shutdownTimeout = 5 * time.Second

func waitForChecks() {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownTimeout):
	}
	ctxCancel()
}

func main() {
	os.Exit(run())
}

// run returns the process exit code. It is separate from main because os.Exit does not run deferred calls.
func run() int {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	flag.Parse()

	CheckByteOrder()

	var err error

	err = loadConfiguration()
	if err != nil {
		log.Printf("[ERROR] %v", err)
		return 1
	}
	ChecksTZ, err = time.LoadLocation(Config.Chart.TimeZone)
	if err != nil {
		log.Println("[WARNING] unknown time zone name, using Local")
		ChecksTZ, err = time.LoadLocation("Local")
		if err != nil || ChecksTZ == nil {
			log.Printf("[ERROR] %v", err)
			return 1
		}
	}

	if len(*checkHost) > 0 {
		var up bool
		var rtt time.Duration
		up, rtt, err = doSingleCheck(*checkHost)
		if err != nil {
			log.Printf("[ERROR] %v", err)
			return 1
		}
		log.Printf("Up: %v, rtt: %v", up, rtt)
		if !up {
			return 1
		}
		return 0
	}

	switch Config.DB.Type {
	case "bolt":
		MonData = &MonDBBolt{}
	case "postgres", "sqlite":
		MonData = &MonDBSQL{}
	case "ql":
		MonData = &MonDBQL{}
	default:
		MonData = &MonDBSQL{}
	}

	err = MonData.Open(Config)
	if err != nil {
		log.Printf("[ERROR] %v", err)
		return 1
	}
	defer MonData.Close()

	if *initDB {
		err = MonData.Init()
		if err != nil {
			log.Printf("[ERROR] %v", err)
			return 1
		}
		return 0
	}

	http.HandleFunc(IndexTemplateHandlerRootEndpoint, IndexTemplateHandler)
	http.HandleFunc(IndexTemplateHandlerHtmlEndpoint, IndexTemplateHandler)
	http.HandleFunc(JsonHostsHandlerEndpoint, JsonHostsHandler)
	http.HandleFunc(JsonChecksHandlerEndpoint, JsonChecksHandler)
	http.HandleFunc(JsonChecksLastHandlerEndpoint, JsonChecksLastHandler)
	http.HandleFunc(HostsTemplateHandlerEndpoint, HostsTemplateHandler)
	http.HandleFunc(ChecksTemplateHandlerEndpoint, ChecksTemplateHandler)
	http.HandleFunc(HostsViewTemplateHandlerEndpoint, HostsViewTemplateHandler)
	http.HandleFunc(ChecksChartEndpoint, checksChart)
	http.HandleFunc(StateChangeParamsHandlerEndpoint, StateChangeParamsTemplateHandler)
	http.HandleFunc(JsonStateChangeParamsHandlerEndpoint, JsonStateChangeParamsHandler)
	http.HandleFunc(JsonBackupHandlerEndpoint, JsonBackupHandler)
	http.HandleFunc(JsonBackupFullHandlerEndpoint, JsonBackupFullHandler)
	http.HandleFunc("/favicon.ico", func(res http.ResponseWriter, req *http.Request) {
		res.Write([]byte{})
	})
	http.HandleFunc(flatpickrCssEndpoint, func(res http.ResponseWriter, req *http.Request) {
		res.Header().Set("Content-Type", "text/css")
		res.Write([]byte(flatpickrCss))
	})
	http.HandleFunc(flatpickrJsEndpoint, func(res http.ResponseWriter, req *http.Request) {
		res.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		res.Write([]byte(flatpickrJs))
	})
	if Config.Checks.AllowSingleChecks {
		http.HandleFunc(JsonCheckHandlerEndpoint, JsonCheckHandler)
	}

	server := &http.Server{
		Addr:         Config.Listen.Address + ":" + Config.Listen.Port,
		Handler:      http.DefaultServeMux,
		ReadTimeout:  time.Duration(Config.Listen.ReadTimeout) * time.Second,
		WriteTimeout: time.Duration(Config.Listen.WriteTimeout) * time.Second,
	}
	doProcess.Store(true)
	go func() {
		e := server.ListenAndServe()
		if e != nil {
			if !errors.Is(e, http.ErrServerClosed) {
				log.Printf("[ERROR] %v", e)
				serverFailed.Store(true)
				doProcess.Store(false)
				//Do not wait for the next check to exit
				ctxCancel()
			}
		}
	}()

	signalChannel := make(chan os.Signal, 2)
	signal.Notify(signalChannel, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signalChannel
		//The second signal stops the program immediately
		signal.Stop(signalChannel)
		doProcess.Store(false)
		close(shutdownChan)
	}()

	dt := time.Duration(Config.Checks.Interval) * time.Second
	retentiont := time.Duration(-Config.Checks.Retention) * time.Second
	var lastTick time.Time
	for doProcess.Load() {
		t := time.Now()
		if Config.Checks.Retention != 0 {
			wg.Go(func() {
				e := MonData.DeleteOldChecks(t.Truncate(dt).Add(retentiont))
				if e != nil {
					log.Printf("[ERROR] %v", e)
				}
			})
		}
		n := nextTick(t, lastTick, dt)
		lastTick = n
		d := n.Sub(t)
		Wait(d)
		if Config.Checks.PerformChecks {
			wg.Go(func() { checkTick(n.UTC()) })
		}
	}

	waitForChecks()
	err = server.Close()
	if err != nil {
		log.Printf("[ERROR] %v", err)
	}

	if serverFailed.Load() {
		return 1
	}
	return 0
}
