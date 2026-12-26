package probe

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Requests that never end must fill the slots and no more.
func TestOpenRequestsAreCapped(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want int
	}{
		{Config{RPS: 20, Timeout: 2 * time.Second}, 70},
		{Config{RPS: 1000, Timeout: 2 * time.Second}, MaxInFlight},
		{Config{RPS: 1000, Timeout: time.Minute}, MaxInFlight},
	} {
		if got := tc.cfg.maxOpen(); got != tc.want {
			t.Errorf("maxOpen(%v rps, %v) = %d, want %d", tc.cfg.RPS, tc.cfg.Timeout, got, tc.want)
		}
	}

	cfg := Config{RPS: 1000, Timeout: 20 * time.Millisecond, Mode: Fresh}
	stop, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	abort, cancelAbort := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancelAbort()
	var open, dropped atomic.Int64
	schedule(stop, abort, cfg, time.Now(), func(r Result) {
		if r.Class == Dropped {
			dropped.Add(1)
		}
	}, func(ctx context.Context, _ Mode) Result {
		open.Add(1)
		<-ctx.Done()
		return Result{}
	})
	if n := open.Load(); n != int64(cfg.maxOpen()) || dropped.Load() < 100 {
		t.Errorf("%d requests were open and %d dropped, want %d open and the rest dropped", n, dropped.Load(), cfg.maxOpen())
	}
}

func testConfig(t *testing.T, url string) Config {
	t.Helper()
	expect, err := ParseStatusSet("2xx")
	if err != nil {
		t.Fatal(err)
	}
	return Config{URL: url, Method: "GET", UserAgent: "x", RPS: 100, Timeout: 3 * time.Second, Mode: Keepalive, Connections: 1, Insecure: true, Expect: expect}
}

// Many requests share a pool of connections that all break on their second
// request. net/http alone would send some of them again and again.
func TestOneRetryAtMost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var mu sync.Mutex
	arrived := map[string]int{} // by request
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for first := true; ; first = false {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					mu.Lock()
					arrived[req.Header.Get("Id")]++
					mu.Unlock()
					time.Sleep(time.Duration(5+mrand.IntN(20)) * time.Millisecond)
					if !first {
						return
					}
					io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				}
			}()
		}
	}()

	c := newClient(testConfig(t, "http://"+ln.Addr().String()))
	defer c.close()
	// The production limit of one idle connection makes long chains rare.
	c.keepalive[0].MaxIdleConnsPerHost = 30
	var wg sync.WaitGroup
	slots := make(chan struct{}, 30)
	for i := range 3000 {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			one := client{cfg: c.cfg, keepalive: c.keepalive, fresh: c.fresh}
			one.cfg.Header = http.Header{"Id": {time.Duration(i).String()}}
			one.do(context.Background(), Keepalive)
		})
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	times := map[int]int{}
	for _, n := range arrived {
		times[n]++
	}
	for n := range times {
		if n > 2 {
			t.Errorf("a request arrived %d times; requests by number of arrivals: %v", n, times)
			break
		}
	}
	if times[2] == 0 {
		t.Error("nothing was retried, so this proves nothing")
	}
}

// A request waits for a new connection, gets a reused one instead, and that one
// breaks. The handshake next to it has nothing to do with the failure.
func TestDropDuringAnotherHandshakeIsNotATLSError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conf := &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if n > 0 { // only the first connection gets a handshake
					io.Copy(io.Discard, c)
					return
				}
				s := tls.Server(c, conf)
				br := bufio.NewReader(s)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				time.Sleep(200 * time.Millisecond)
				io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				http.ReadRequest(br)
			}()
		}
	}()

	cfg := testConfig(t, "https://"+ln.Addr().String())
	cfg.Method = "POST" // not retried
	c := newClient(cfg)
	defer c.close()
	var wg sync.WaitGroup
	wg.Go(func() {
		if r := c.do(context.Background(), Keepalive); r.Class != OK {
			t.Errorf("first request: %s (%s)", r.Class, r.Detail)
		}
	})
	time.Sleep(100 * time.Millisecond)
	if r := c.do(context.Background(), Keepalive); r.Class != ConnReset {
		t.Errorf("second request: %s (%s), want %s", r.Class, r.Detail, ConnReset)
	}
	wg.Wait()
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
