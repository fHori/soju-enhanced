package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"codeberg.org/emersion/soju"
)

type retryListener struct {
	net.Listener
	Logger soju.Logger

	delay time.Duration
}

func (ln *retryListener) Accept() (net.Conn, error) {
	for {
		conn, err := ln.Listener.Accept()
		if ne, ok := err.(net.Error); ok && ne.Temporary() {
			if ln.delay == 0 {
				ln.delay = 5 * time.Millisecond
			} else {
				ln.delay *= 2
			}
			if max := 1 * time.Second; ln.delay > max {
				ln.delay = max
			}
			if ln.Logger != nil {
				ln.Logger.Printf("listener %v: accept error (retrying in %v): %v", ln.Addr(), ln.delay, err)
			}
			time.Sleep(ln.delay)
		} else {
			ln.delay = 0
			return conn, err
		}
	}
}

type listenConfig interface {
	Listen(ctx context.Context, network, address string) (net.Listener, error)
}

// retryListenConfig wraps each connection returned by a nested listenConfig
// inside a retryListener.
type retryListenConfig struct {
	Config listenConfig
	Logger soju.Logger
}

func (lc retryListenConfig) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	ln, err := lc.Config.Listen(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &retryListener{Listener: ln, Logger: lc.Logger}, nil
}

// multiListener is a net.Listener which combines several underlying listeners.
//
// Provides a unified interface across kernels with traditional single-family
// sockets and kernels with sockets which allow listening on multiple addresses
// with a single socket.
//
// Accept errors raised by a single listener tear down all listeners.
type multiListener struct {
	listeners []net.Listener

	ch        chan net.Conn
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup

	mu         sync.Mutex
	acceptErrs []error
}

func newMultiListener(listeners ...net.Listener) net.Listener {
	ln := &multiListener{
		listeners: listeners,
		ch:        make(chan net.Conn),
	}
	ln.wg.Add(len(listeners))
	for _, sub := range listeners {
		go ln.serve(sub)
	}
	return ln
}

func (ln *multiListener) serve(sub net.Listener) {
	defer ln.wg.Done()
	for {
		conn, err := sub.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				ln.mu.Lock()
				ln.acceptErrs = append(ln.acceptErrs, err)
				ln.mu.Unlock()
			}
			go ln.Close()
			return
		}
		ln.ch <- conn
	}
}

func (ln *multiListener) Accept() (net.Conn, error) {
	conn, ok := <-ln.ch
	if ok {
		return conn, nil
	}

	// Once all connections have been drained, return underlying listeners'
	// Accept errors
	if len(ln.acceptErrs) > 0 {
		return nil, errors.Join(ln.acceptErrs...)
	}
	return nil, net.ErrClosed
}

func (ln *multiListener) Close() error {
	ln.closeOnce.Do(func() {
		var errs []error
		for _, sub := range ln.listeners {
			if err := sub.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		ln.closeErr = errors.Join(errs...)

		ln.wg.Wait()
		close(ln.ch)
	})
	return ln.closeErr
}

func (ln *multiListener) Addr() net.Addr {
	addrs := make([]net.Addr, len(ln.listeners))
	for i, sub := range ln.listeners {
		addrs[i] = sub.Addr()
	}
	return multiAddr(addrs)
}

// multiAddr combines the addresses of all underlying listeners.
// It is only meant for display and is not a valid target for Dial.
type multiAddr []net.Addr

func (a multiAddr) Network() string {
	networks := make([]string, len(a))
	for i, addr := range a {
		networks[i] = addr.Network()
	}
	return strings.Join(networks, "+")
}

func (a multiAddr) String() string {
	addrs := make([]string, len(a))
	for i, addr := range a {
		addrs[i] = addr.String()
	}
	return strings.Join(addrs, ", ")
}

// listenAll binds a listener for the provided network and address.
//
// Network "tcp" here is taken to mean "tcp4"+"tcp6", regardless of the
// current kernel's convention. A separate inner listener is set up for each
// matching address family and address.
func listenAll(ctx context.Context, lc listenConfig, network, address string) (net.Listener, error) {
	if network != "tcp" {
		return lc.Listen(ctx, network, address)
	}

	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	ip := net.ParseIP(host)
	var targets []net.IP
	if host == "" || ip.Equal(net.IPv6unspecified) {
		// Wildcard: bind both address families explicitly. This includes "::",
		// which net.Listen treats as both families too.
		hasIPv4, hasIPv6, err := probeAvailableInterfaces()
		if err != nil {
			return nil, err
		}
		if hasIPv4 {
			targets = append(targets, net.ParseIP("0.0.0.0"))
		}
		if hasIPv6 {
			targets = append(targets, net.ParseIP("::"))
		}
	} else if ip != nil {
		targets = []net.IP{ip}
	} else {
		// Hostname: resolve it and bind every returned address.
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]struct{}) // Set of seen addresses.
		for _, addr := range addrs {
			ip := addr.String()
			if _, ok := seen[ip]; ok {
				continue
			}
			seen[ip] = struct{}{}
			targets = append(targets, addr.IP)
		}
	}

	var listeners []net.Listener
	for _, ip := range targets {
		network := tcpNetworkForIP(ip)
		addr := net.JoinHostPort(ip.String(), port)
		ln, err := lc.Listen(ctx, network, addr)
		if err != nil {
			for _, ln := range listeners {
				ln.Close()
			}
			return nil, err
		}
		listeners = append(listeners, ln)
	}

	switch len(listeners) {
	case 0:
		return nil, errors.New("failed to set up any listener")
	case 1:
		return listeners[0], nil
	default:
		return newMultiListener(listeners...), nil
	}
}

// tcpNetworkForIP returns "tcp4" or "tcp6" acording to the provided IP address.
func tcpNetworkForIP(ip net.IP) string {
	if ip.To4() != nil {
		return "tcp4"
	}
	return "tcp6"
}

func probeAvailableInterfaces() (hasIPv4, hasIPv6 bool, err error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false, false, err
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return false, false, err
		}
		for _, addr := range addrs {
			var ip net.IP
			switch addr := addr.(type) {
			case *net.IPAddr:
				ip = addr.IP
			case *net.IPNet:
				ip = addr.IP
			}
			if ip.To4() != nil {
				hasIPv4 = true
			} else if ip.To16() != nil {
				hasIPv6 = true
			}
		}
	}

	return hasIPv4, hasIPv6, nil
}
