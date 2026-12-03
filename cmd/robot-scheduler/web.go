package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/voixy25/robot-scheduler/internal/dashboard"
)

// listenLocal binds the dashboard. Loopback is required unless allowLAN is set,
// in which case any address (for example 0.0.0.0) is accepted so phones on the
// same network can reach it.
func listenLocal(addr string, allowLAN bool) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	if allowLAN {
		return net.Listen("tcp", net.JoinHostPort(host, port))
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("dashboard requires a loopback address (or --web-lan), got %q", host)
	}
	return net.Listen("tcp", net.JoinHostPort(host, port))
}

func serveDashboard(listener net.Listener, d *dashboard.Dashboard, cancel context.CancelCauseFunc) func() {
	server := &http.Server{Handler: d, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel(fmt.Errorf("dashboard: %w", err))
		}
	}()
	return func() {
		// Ending the camera feeds first lets streaming viewers finish, so the
		// drain below only waits for short requests such as /stats or /controls.
		d.Close()
		// A drain timeout already force-closed the server; the run's own result matters more.
		_ = shutdownServer(server, httpDrainTimeout)
		<-done
	}
}

// configureLibrary adds evaluation artifacts and --record sessions to a dashboard.
func configureLibrary(d *dashboard.Dashboard, o options) error {
	if o.evaluation != "" {
		if err := d.EnableEvaluation(o.evaluation); err != nil {
			return err
		}
	}
	if o.sessions != "" {
		if err := d.AddSessionDir(o.sessions); err != nil {
			return err
		}
	}
	if o.record != "" {
		return d.SetRecordSession(o.record)
	}
	return nil
}

// lanURLs lists dashboard URLs a phone on the local network can open.
func lanURLs(listener net.Listener, scheme string) []string {
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		return nil
	}
	if !addr.IP.IsUnspecified() {
		return []string{fmt.Sprintf("%s://%s/record", scheme, addr)}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var urls []string
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.To4() == nil || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		urls = append(urls, fmt.Sprintf("%s://%s/record", scheme, net.JoinHostPort(ipnet.IP.String(), fmt.Sprint(addr.Port))))
	}
	return urls
}

// openDashboardListener binds --web, adding HTTPS when --web-tls is set.
func openDashboardListener(o options) (net.Listener, string, error) {
	listener, err := listenLocal(o.web, o.webLAN)
	if err != nil {
		return nil, "", err
	}
	if !o.webTLS {
		return listener, "http", nil
	}
	tlsListener, err := selfSignedTLS(listener)
	if err != nil {
		listener.Close()
		return nil, "", err
	}
	return tlsListener, "https", nil
}

func printDashboardURLs(w io.Writer, o options, listener net.Listener, scheme string) {
	fmt.Fprintf(w, "Dashboard %s://%s\n", scheme, listener.Addr())
	if o.webLAN {
		for _, u := range lanURLs(listener, scheme) {
			fmt.Fprintf(w, "Phone recorder %s\n", u)
		}
	}
}
