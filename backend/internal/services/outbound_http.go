package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func drainAndCloseHTTPResponse(resp *http.Response, maxBytes int64) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = 64 << 10
	}
	_, readErr := io.Copy(io.Discard, io.LimitReader(resp.Body, maxBytes))
	return errors.Join(readErr, resp.Body.Close())
}

func validateOutboundPublicURL(ctx context.Context, rawURL, label string) error {
	if label == "" {
		label = "URL"
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || len(rawURL) > 2048 {
		return fmt.Errorf("%s is empty or too long", label)
	}
	u, err := url.ParseRequestURI(rawURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid %s", label)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s must use http or https", label)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not contain credentials", label)
	}
	if u.Fragment != "" {
		return fmt.Errorf("%s must not contain a fragment", label)
	}
	if port := u.Port(); port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value < 1 || value > 65535 {
			return fmt.Errorf("%s contains an invalid port", label)
		}
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
	if err != nil {
		return fmt.Errorf("resolve %s host: %w", label, err)
	}
	if len(addresses) == 0 {
		return fmt.Errorf("%s host has no IP addresses", label)
	}
	for _, address := range addresses {
		if isUnsafeWebhookIP(address.IP) {
			return fmt.Errorf("%s must point only to public addresses", label)
		}
	}
	return nil
}

func newPublicHTTPClient(timeout time.Duration, maxRedirects int) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          20,
		MaxIdleConnsPerHost:   4,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("invalid outbound address: %w", err)
			}
			addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve outbound host: %w", err)
			}
			if len(addresses) == 0 {
				return nil, fmt.Errorf("outbound host has no IP addresses")
			}
			for _, resolved := range addresses {
				if isUnsafeWebhookIP(resolved.IP) {
					return nil, fmt.Errorf("outbound host resolved to a non-public address")
				}
			}
			var lastErr error
			for _, resolved := range addresses {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("no public address was dialled")
			}
			return nil, fmt.Errorf("connect outbound host: %w", lastErr)
		},
	}

	client := &http.Client{Transport: transport, Timeout: timeout}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if maxRedirects <= 0 {
			return fmt.Errorf("redirects are not allowed")
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("too many redirects")
		}
		return validateOutboundPublicURL(req.Context(), req.URL.String(), "redirect URL")
	}
	return client
}
