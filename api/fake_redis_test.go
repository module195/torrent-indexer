package handler

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/module195/torrent-indexer/cache"
)

// fakeRedisHost is a loopback address of the tests' own: the port is fixed in
// cache.NewRedis, and a developer's Redis on 127.0.0.1 must not be touched.
const fakeRedisHost = "127.0.0.47"

// testRedis starts an in-memory Redis for the test and makes cache.NewRedis
// reach it. The tests that need one used to be skipped in CI, and to write to
// (and delete from) whatever Redis the developer had running.
func testRedis(t *testing.T) *cache.Redis {
	t.Helper()
	ln, err := net.Listen("tcp", fakeRedisHost+":6379")
	if err != nil {
		t.Skipf("no loopback address for the test Redis: %v", err)
	}
	f := &fakeRedis{values: map[string]string{}, hashes: map[string]map[string]string{}, expires: map[string]time.Time{}}
	t.Cleanup(func() { _ = ln.Close() })
	t.Setenv("REDIS_HOST", fakeRedisHost)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	r := cache.NewRedis()
	if err := r.SetWithExpiration(context.Background(), "test:ping", []byte("1"), time.Minute); err != nil {
		t.Fatal("test Redis:", err)
	}
	return r
}

type fakeRedis struct {
	mu      sync.Mutex
	values  map[string]string
	hashes  map[string]map[string]string
	expires map[string]time.Time
}

func (f *fakeRedis) serve(c net.Conn) {
	defer c.Close()
	rd := bufio.NewReader(c)
	var queued [][]string
	inTx := false
	for {
		args, err := readRESP(rd)
		if err != nil || len(args) == 0 {
			return
		}
		var reply string
		switch cmd := strings.ToUpper(args[0]); {
		case cmd == "MULTI":
			inTx, reply = true, "+OK\r\n"
		case cmd == "EXEC":
			reply = fmt.Sprintf("*%d\r\n", len(queued))
			for _, q := range queued {
				reply += f.do(q)
			}
			inTx, queued = false, nil
		case inTx:
			queued, reply = append(queued, args), "+QUEUED\r\n"
		default:
			reply = f.do(args)
		}
		if _, err := io.WriteString(c, reply); err != nil {
			return
		}
	}
}

func readRESP(rd *bufio.Reader) ([]string, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for k := range args {
		if line, err = rd.ReadString('\n'); err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(line[1:]))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(rd, buf); err != nil {
			return nil, err
		}
		args[k] = string(buf[:size])
	}
	return args, nil
}

func bulk(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

func (f *fakeRedis) do(args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for k, at := range f.expires {
		if now.After(at) {
			delete(f.values, k)
			delete(f.hashes, k)
			delete(f.expires, k)
		}
	}
	get := func(k string) string {
		if v, ok := f.values[k]; ok {
			return bulk(v)
		}
		return "$-1\r\n"
	}
	count := func(n int) string { return fmt.Sprintf(":%d\r\n", n) }
	switch strings.ToUpper(args[0]) {
	case "PING":
		return "+PONG\r\n"
	case "GET":
		return get(args[1])
	case "MGET":
		out := fmt.Sprintf("*%d\r\n", len(args)-1)
		for _, k := range args[1:] {
			out += get(k)
		}
		return out
	case "SET", "SETNX":
		var ttl time.Duration
		nx := strings.EqualFold(args[0], "SETNX")
		for k := 3; k < len(args); k++ {
			switch strings.ToUpper(args[k]) {
			case "NX":
				nx = true
			case "EX", "PX":
				n, _ := strconv.Atoi(args[k+1])
				ttl = time.Duration(n) * time.Millisecond
				if strings.EqualFold(args[k], "EX") {
					ttl = time.Duration(n) * time.Second
				}
				k++
			}
		}
		if _, ok := f.values[args[1]]; ok && nx {
			return "$-1\r\n"
		}
		f.values[args[1]] = args[2]
		delete(f.expires, args[1])
		if ttl > 0 {
			f.expires[args[1]] = now.Add(ttl)
		}
		return "+OK\r\n"
	case "EXISTS", "DEL":
		n := 0
		for _, k := range args[1:] {
			_, isValue := f.values[k]
			_, isHash := f.hashes[k]
			if isValue || isHash {
				n++
			}
			if strings.EqualFold(args[0], "DEL") {
				delete(f.values, k)
				delete(f.hashes, k)
				delete(f.expires, k)
			}
		}
		return count(n)
	case "EXPIRE":
		n, _ := strconv.Atoi(args[2])
		f.expires[args[1]] = now.Add(time.Duration(n) * time.Second)
		return count(1)
	case "HSET":
		if f.hashes[args[1]] == nil {
			f.hashes[args[1]] = map[string]string{}
		}
		f.hashes[args[1]][args[2]] = args[3]
		return count(1)
	case "HLEN":
		return count(len(f.hashes[args[1]]))
	case "HDEL":
		for _, field := range args[2:] {
			delete(f.hashes[args[1]], field)
		}
		return count(len(args) - 2)
	case "HGETALL":
		h := f.hashes[args[1]]
		out := fmt.Sprintf("*%d\r\n", 2*len(h))
		for k, v := range h {
			out += bulk(k) + bulk(v)
		}
		return out
	}
	return "-ERR unknown command\r\n" // HELLO: go-redis falls back to RESP2
}
