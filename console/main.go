// Package main serves the LAN-only UU management console.
package main

import (
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var page []byte

const certFile = "/etc/uu-console.pem"

func certificate(ip string) (tls.Certificate, error) {
	if pair, err := tls.LoadX509KeyPair(certFile, certFile); err == nil {
		cert, e := x509.ParseCertificate(pair.Certificate[0])
		if e == nil && cert.VerifyHostname(ip) == nil && time.Until(cert.NotAfter) > 24*time.Hour {
			return pair, nil
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	c := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "OpenWrt-UU"}, NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), IPAddresses: []net.IP{net.ParseIP(ip)}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	raw, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	data := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})...)
	if err = os.WriteFile(certFile+".new", data, 0600); err == nil {
		err = os.Rename(certFile+".new", certFile)
	}
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(data, data)
}

func address(dev string) (string, string) {
	i, err := net.InterfaceByName(dev)
	if err != nil {
		return "", ""
	}
	addrs, _ := i.Addrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.String(), i.HardwareAddr.String()
		}
	}
	return "", ""
}

func field(path, name string) string {
	data, _ := os.ReadFile(path)
	for line := range strings.SplitSeq(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, name+"="); ok {
			return strings.Trim(v, "'\"")
		}
	}
	return ""
}

var gzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	status      int
	wroteHeader bool
}

func (g *gzipResponseWriter) skipBody() bool {
	return g.status == http.StatusNoContent || g.status == http.StatusNotModified || (g.status >= 300 && g.status < 400)
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	g.status = code
	if g.skipBody() {
		g.ResponseWriter.WriteHeader(code)
		return
	}
	g.Header().Del("Content-Length")
	g.Header().Set("Content-Encoding", "gzip")
	g.Header().Add("Vary", "Accept-Encoding")
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(p))
		}
		g.WriteHeader(http.StatusOK)
	}
	if g.skipBody() {
		return g.ResponseWriter.Write(p)
	}
	if g.gz == nil {
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(g.ResponseWriter)
		g.gz = gz
	}
	return g.gz.Write(p)
}

func (g *gzipResponseWriter) Close() {
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipPool.Put(g.gz)
		g.gz = nil
	} else if g.Header().Get("Content-Encoding") == "gzip" {
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(g.ResponseWriter)
		_ = gz.Close()
		gz.Reset(io.Discard)
		gzipPool.Put(gz)
	}
}

func handler(ip string) http.Handler {
	a := auth{sessions: make(map[string]session), sessionFile: defaultSessionFile, controller: newUUController()}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			gw := &gzipResponseWriter{ResponseWriter: w}
			defer gw.Close()
			w = gw
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https://uu.fp.ps.netease.com https://uum.fp.ps.netease.com; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Host != ip && r.Host != ip+":443" {
			http.Error(w, "Forbidden", 403)
			return
		}
		if r.Method != "GET" && (r.Method != "POST" || r.Header.Get("Origin") != "https://"+ip || (r.Header.Get("Content-Type") != "application/json" && !(r.URL.Path == "/upload" && r.Header.Get("Content-Type") == "application/octet-stream"))) {
			http.Error(w, "Forbidden", 403)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(page)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 85*time.Second)
		defer cancel()
		path := r.URL.Path
		if r.Method == "POST" && (path == "/login" || path == "/setup") {
			var c credentials
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&c) != nil {
				http.Error(w, "请求无效", 400)
				return
			}
			a.login(ctx, w, c, path == "/setup")
			return
		}
		hash, err := shadow()
		if err != nil {
			http.Error(w, "系统账户不可用", 500)
			return
		}
		logout := r.Method == "POST" && path == "/logout"
		ok := a.authorizedWithRenew(w, r, hash, logout)
		if logout {
			setCookie(w, "", -1)
			w.WriteHeader(204)
			return
		}
		if r.Method == "GET" && path == "/status" {
			data := map[string]any{"setup": hash == "", "authenticated": ok}
			if ok {
				data["pending"] = pending()
				data["gameControl"] = a.controller != nil
				data["lan"], data["sn"] = address("br-lan")
				data["wan"], _ = address("eth0")
				data["firmware"] = field("/etc/openwrt_release", "DISTRIB_RELEASE")
				data["version"] = field("/etc/uu-release", "UU_VERSION")
				data["running"] = exec.CommandContext(ctx, "pidof", "uuplugin").Run() == nil
				logs, _ := exec.CommandContext(ctx, "uuctl", "log").Output()
				lines := strings.Split(strings.TrimSpace(string(logs)), "\n")
				data["logs"] = strings.Join(lines[max(0, len(lines)-8):], "\n")
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(data)
			return
		}
		if !ok {
			if r.Method == http.MethodGet && path == "/games" {
				http.Redirect(w, r, "/?next=/games", http.StatusSeeOther)
				return
			}
			http.Error(w, "请重新登录", 401)
			return
		}
		a.manage(ctx, w, r)
	})
}

func httpRedirectHandler(ip string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != ip && r.Host != ip+":80" {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		target := "https://" + ip + "/"
		if p := r.URL.EscapedPath(); p != "" {
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			for strings.HasPrefix(p, "//") {
				p = p[1:]
			}
			target = "https://" + ip + p
		}
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "setup" {
		ip, _ := address("br-lan")
		pair, err := tls.LoadX509KeyPair(certFile, certFile)
		if err != nil || ip == "" {
			log.Fatal("请等待 LAN 和管理服务就绪")
		}
		fmt.Printf("https://%s/\nSHA-256: %X\n", ip, sha256.Sum256(pair.Certificate[0]))
		return
	}
	if _, err := os.Stat(previous); err == nil {
		if err := os.Rename(previous, "/etc/config/network"); err != nil {
			log.Fatal(err)
		}
		reload()
	}
	for {
		ip, _ := address("br-lan")
		if ip == "" {
			time.Sleep(2 * time.Second)
			continue
		}
		pair, err := certificate(ip)
		if err != nil {
			log.Fatal(err)
		}
		srv := &http.Server{Addr: ip + ":443", Handler: handler(ip), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 80 * time.Second, WriteTimeout: 95 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}
		httpSrv := &http.Server{Addr: ip + ":80", Handler: httpRedirectHandler(ip), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 4096}
		done := make(chan error, 1)
		go func() { done <- srv.ListenAndServeTLS("", "") }()
		go func() {
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("http redirect listener on %s:80 unavailable: %v", ip, err)
			}
		}()
		for {
			select {
			case err := <-done:
				httpSrv.Close()
				log.Fatal(err)
			case <-time.After(5 * time.Second):
			}
			if current, _ := address("br-lan"); current != ip {
				srv.Close()
				httpSrv.Close()
				break
			}
		}
	}
}
