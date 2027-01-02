package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"
)

// ownServer is a server process started by a test, known to be the one that
// answers on its port.
type ownServer struct {
	cmd   *exec.Cmd
	port  int
	base  string
	ended chan struct{} // closed when the process has ended
}

// startOwnServer starts command on a free port and returns when that server
// answers. A test cannot keep a port for a server it starts later: another test
// may take it meanwhile and answer in its place. The ports are therefore outside
// the range the system gives to listeners that ask for any port, the answer has
// to be a crewship server's, and a taken port means another try on the next.
func startOwnServer(t *testing.T, command func(port int) *exec.Cmd) *ownServer {
	t.Helper()
	return startOwnServerOn(t, func() int { return 20000 + rand.IntN(10000) }, command)
}

func startOwnServerOn(t *testing.T, pick func() int, command func(port int) *exec.Cmd) *ownServer {
	t.Helper()
	for try := 0; try < 20; try++ {
		port := pick()
		if portTaken(port) {
			continue
		}
		s := &ownServer{cmd: command(port), port: port, base: fmt.Sprintf("http://127.0.0.1:%d", port), ended: make(chan struct{})}
		if err := s.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = s.cmd.Wait(); close(s.ended) }()
		if s.answers(90 * time.Second) {
			return s
		}
		running := s.running()
		s.stop(os.Kill, time.Minute)
		if !portTaken(port) {
			t.Fatalf("the server did not start on port %d (ended by itself: %v)", port, !running)
		}
		t.Logf("port %d was taken by another process, trying the next one", port)
	}
	t.Fatal("no free port for the server")
	return nil
}

// answers waits until this process answers. One that could not have the port
// ends by itself, whoever answers there.
func (s *ownServer) answers(limit time.Duration) bool {
	client := &http.Client{Timeout: 5 * time.Second}
	for deadline := time.Now().Add(limit); time.Now().Before(deadline) && s.running(); time.Sleep(100 * time.Millisecond) {
		resp, err := client.Get(s.base + "/healthz")
		if err != nil {
			continue
		}
		var health struct {
			Service string `json:"service"`
		}
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK && health.Service == "crewshipd" {
			return s.running()
		}
	}
	return false
}

func (s *ownServer) running() bool {
	select {
	case <-s.ended:
		return false
	default:
		return true
	}
}

// stop sends the signal and waits; a server that outlives the limit is killed
// and false returned.
func (s *ownServer) stop(signal os.Signal, limit time.Duration) bool {
	_ = s.cmd.Process.Signal(signal)
	select {
	case <-s.ended:
		return true
	case <-time.After(limit):
		_ = s.cmd.Process.Kill()
		<-s.ended
		return false
	}
}

func portTaken(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return true
	}
	_ = l.Close()
	return false
}

// Another process takes the port after it was picked and answers every request
// with 200, as a stand-in model of another test did.
func TestStartOwnServer_PortTakenMeanwhile(t *testing.T) {
	var foreign net.Listener
	var ports []int
	s := startOwnServerOn(t, func() int {
		for {
			if port := 20000 + rand.IntN(10000); !portTaken(port) {
				ports = append(ports, port)
				return port
			}
		}
	}, func(port int) *exec.Cmd {
		if foreign == nil {
			var err error
			if foreign, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
				t.Fatal(err)
			}
			go func() {
				_ = http.Serve(foreign, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"content":[{"text":"ok","type":"text"}],"stop_reason":"end_turn"}`))
				}))
			}()
		}
		child := exec.Command(os.Args[0], "-test.run=^TestStartOwnServer_Child$")
		child.Env = append(os.Environ(), fmt.Sprintf("OWN_SERVER_TEST_PORT=%d", port))
		return child
	})
	defer foreign.Close()
	defer s.stop(os.Kill, time.Minute)
	if len(ports) != 2 || s.port != ports[1] {
		t.Errorf("server on port %d after picking %v, want the second", s.port, ports)
	}
}

// TestStartOwnServer_Child is the server process of the test above.
func TestStartOwnServer_Child(t *testing.T) {
	port := os.Getenv("OWN_SERVER_TEST_PORT")
	if port == "" {
		t.Skip("only runs as a child process")
	}
	time.Sleep(500 * time.Millisecond) // the other one answers first
	if err := http.ListenAndServe("127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"service":"crewshipd"}`))
	})); err != nil {
		t.Fatal(err)
	}
}
