/*	Copyright [2024] [Elia Renzoni]
*
*   Licensed under the Apache License, Version 2.0 (the "License");
*   you may not use this file except in compliance with the License.
*   You may obtain a copy of the License at
*
*      http://www.apache.org/licenses/LICENSE-2.0
*
*   Unless required by applicable law or agreed to in writing, software
*   distributed under the License is distributed on an "AS IS" BASIS,
*   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
*   See the License for the specific language governing permissions and
*   limitations under the License.
 */

/*
*	End-to-end tests: a real cluster of 3 replicas (seed 127.0.0.1:5050, 5051, 5052)
*	runs inside the test process, wired exactly as in server/server.go, with shorter
*	timeouts. The tests talk to it over TCP, as clients and replicas do.
*
*	They take about a minute: skip them with  go test -short ./...
**/
package e2e

import (
	"encoding/json"
	"fmt"
	"knucklesdb/client"
	"knucklesdb/consensus"
	"knucklesdb/server/node"
	"knucklesdb/store"
	"knucklesdb/swim"
	"knucklesdb/vvector"
	"knucklesdb/wal"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	id "github.com/google/uuid"
)

const (
	seedAddr     = "127.0.0.1:5050"
	replica1Addr = "127.0.0.1:5051"
	replica2Addr = "127.0.0.1:5052"
)

type testReplica struct {
	addr    string
	store   *store.KnucklesMap
	manager *swim.ClusterManager
}

var (
	cluster      map[string]*testReplica
	clusterOnce  sync.Once
	clusterError string
)

// the replicas read join.yaml and write wal.txt in the working directory:
// run them in a temporary one.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "knucklesdb-e2e")
	if err != nil {
		panic(err)
	}
	os.WriteFile(dir+"/join.yaml", []byte("seed_address: 127.0.0.1\nseed_listen_port: 5050\n"), 0644)
	os.Chdir(dir)

	code := m.Run()

	os.RemoveAll(dir)
	os.Exit(code)
}

// same wiring as server/server.go
func startReplica(host, port string) *testReplica {
	timeoutDuration := 2 * time.Second
	kHelperNodes := 2
	routineSchedulingTime := 1 * time.Second
	replicaUUID := id.New()

	syncJoin := &sync.WaitGroup{}
	syncJoin.Add(1)

	errorsLogger := wal.NewErrorsLogger()
	infoLogger := wal.NewInfoLogger()

	versionVectorMarshaler := vvector.NewVersionVectorMarshaler()
	infectionBuffer := consensus.NewInfectionBuffer(versionVectorMarshaler, errorsLogger)
	gossipAntiEntropy := consensus.NewGossip(host, port, infectionBuffer, replicaUUID, timeoutDuration, infoLogger, errorsLogger)
	versioningUtils := vvector.NewDataVersioning()

	walLogger := wal.NewWAL(errorsLogger)
	queueUpdateLogger := wal.NewLockFreeQueue(walLogger, infoLogger)

	cluster := swim.NewCluster()
	marshaler := swim.NewProtocolMarshaler()
	spreader := swim.NewDissemination(host, port, timeoutDuration, infoLogger, errorsLogger, cluster, marshaler)
	joiner := swim.NewClusterManager(syncJoin, cluster, errorsLogger, spreader)
	antiEntropy := consensus.NewAntiEntropy(host, port, gossipAntiEntropy, joiner, infoLogger)
	swimFailureDetector := swim.NewSWIMFailureDetector(joiner, cluster, marshaler, kHelperNodes, routineSchedulingTime, timeoutDuration, infoLogger, errorsLogger, spreader)

	bufferPool := store.NewBufferPool()
	failureDetector := store.NewDetectorBuffer(bufferPool, infoLogger)
	updateQueue := store.NewSingularUpdateQueue(failureDetector)
	recover := store.NewRecover(queueUpdateLogger, walLogger, infoLogger)
	storeMap := store.NewKnucklesMap(bufferPool, store.NewAddressBinder(), store.NewSpookyHash(1), updateQueue, recover, infectionBuffer)
	replica := node.NewReplica(host, port, replicaUUID, storeMap, timeoutDuration, marshaler, joiner, errorsLogger, infoLogger, spreader, gossipAntiEntropy, versioningUtils, syncJoin)

	correctPort, _ := strconv.Atoi(port)
	if isSeed, _ := joiner.IsSeed(host, correctPort); !isSeed {
		go joiner.JoinRequest(host, port)
	}

	go swimFailureDetector.ClusterFailureDetection()
	go updateQueue.UpdateQueueReader()
	go queueUpdateLogger.EntryReader()
	go infectionBuffer.ReadInfectionToSpread()
	go antiEntropy.ScheduleAntiEntropy()
	go replica.Start()

	return &testReplica{addr: net.JoinHostPort(host, port), store: storeMap, manager: joiner}
}

// starts the cluster once, for all the tests, and waits until the membership is complete
func startCluster(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("end-to-end test: skipped with -short")
	}

	clusterOnce.Do(func() {
		// the seed address is fixed: the ports must be free
		for _, addr := range []string{seedAddr, replica1Addr, replica2Addr} {
			listener, err := net.Listen("tcp", addr)
			if err != nil {
				clusterError = fmt.Sprintf("%s is busy (is a KnucklesDB server running?): %v", addr, err)
				return
			}
			listener.Close()
		}

		cluster = make(map[string]*testReplica)
		for _, addr := range []string{seedAddr, replica1Addr, replica2Addr} {
			host, port, _ := net.SplitHostPort(addr)
			cluster[addr] = startReplica(host, port)
			time.Sleep(500 * time.Millisecond)
		}

		// the seed knows the 2 replicas; each replica knows the seed, itself and the other one
		ok := eventually(15*time.Second, func() bool {
			return cluster[seedAddr].manager.GetClusterLen() == 2 &&
				cluster[replica1Addr].manager.GetClusterLen() == 3 &&
				cluster[replica2Addr].manager.GetClusterLen() == 3
		})
		if !ok {
			clusterError = fmt.Sprintf("the membership was not complete: seed %d nodes, 5051 %d, 5052 %d (want 2, 3, 3)",
				cluster[seedAddr].manager.GetClusterLen(), cluster[replica1Addr].manager.GetClusterLen(), cluster[replica2Addr].manager.GetClusterLen())
		}
	})

	if clusterError != "" {
		t.Fatal(clusterError)
	}
}

/* ------------------------------------------------------------------ helpers */

func eventually(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return condition()
}

// one "set", the same message the client sends
func setOnce(addr, key, value string) error {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))

	message, _ := json.Marshal(map[string]any{"type": "set", "key": []byte(key), "value": []byte(value)})
	conn.Write(message)
	reply := make([]byte, 1024)
	_, err = conn.Read(reply)
	return err
}

// heartbeat keeps writing the pair on the node every 300ms, like a service does,
// so the clock eviction does not remove it. value can change while it runs.
type heartbeat struct {
	lock  sync.Mutex
	value string
	stop  chan struct{}
	done  chan struct{}
}

func startHeartbeat(addr, key, value string) *heartbeat {
	h := &heartbeat{value: value, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			h.lock.Lock()
			v := h.value
			h.lock.Unlock()
			setOnce(addr, key, v)

			select {
			case <-h.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return h
}

func (h *heartbeat) set(value string) {
	h.lock.Lock()
	h.value = value
	h.lock.Unlock()
}

func (h *heartbeat) Stop() {
	close(h.stop)
	<-h.done
}

// reads the key from the replica store: value and version
func (r *testReplica) get(key string) (string, int, bool) {
	err, value, version := r.store.Get([]byte(key))
	if err != nil {
		return "", 0, false
	}
	return string(value), version, true
}

// sends a gossip message to a replica, as another replica does, and returns its ack
func sendGossip(t *testing.T, addr string, replicaUUID id.UUID, clock int, pipeline []vvector.VersionVectorMessage) int {
	t.Helper()
	message, _ := json.Marshal(consensus.PipelinedMessage{
		MessageType:  "gossip",
		RemoteAddr:   "127.0.0.1:1",
		ReplicaUUID:  replicaUUID,
		LogicalClock: clock,
		Pipeline:     pipeline,
	})

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	conn.Write(message)

	reply := make([]byte, 1024)
	n, err := conn.Read(reply)
	if err != nil {
		t.Fatalf("no ack from %s: %v", addr, err)
	}
	var ack swim.AckMessage
	json.Unmarshal(reply[:n], &ack)
	return ack.AckContent
}

func pair(key, value string, version int) vvector.VersionVectorMessage {
	return vvector.VersionVectorMessage{Key: []byte(key), Value: []byte(value), Version: version}
}

/* -------------------------------------------------------------------- tests */

// SWIM membership: every node joins through the seed and learns the others
func TestE2EClusterMembership(t *testing.T) {
	startCluster(t)
	t.Logf("membership complete: seed %d nodes, 5051 %d, 5052 %d",
		cluster[seedAddr].manager.GetClusterLen(), cluster[replica1Addr].manager.GetClusterLen(), cluster[replica2Addr].manager.GetClusterLen())
}

// Gossip: the clients write only to the seed, and every replica receives the data
func TestE2EGossipReplicatesClientWrites(t *testing.T) {
	startCluster(t)

	services := map[string]string{"svc-auth": "10.0.0.1", "svc-billing": "10.0.0.2"}
	for key, value := range services {
		h := startHeartbeat(seedAddr, key, value)
		defer h.Stop()
	}

	for _, addr := range []string{seedAddr, replica1Addr, replica2Addr} {
		for key, value := range services {
			var got string
			ok := eventually(20*time.Second, func() bool {
				got, _ = client.NewClientGet(addr).Get([]byte(key))
				return got == value
			})
			if !ok {
				t.Errorf("%s: %s = %q, want %q", addr, key, got, value)
			}
		}
	}
}

// Version vectors: after an update on the seed, all the replicas converge
// to the same value with the same version
func TestE2EVersionsConvergeAfterAnUpdate(t *testing.T) {
	startCluster(t)
	const key = "svc-versioned"

	h := startHeartbeat(seedAddr, key, "address-1")
	defer h.Stop()

	waitConverged := func(wantValue string, wantVersion int) {
		t.Helper()
		for _, addr := range []string{seedAddr, replica1Addr, replica2Addr} {
			var value string
			var version int
			ok := eventually(20*time.Second, func() bool {
				value, version, _ = cluster[addr].get(key)
				return value == wantValue && version == wantVersion
			})
			if !ok {
				t.Errorf("%s: got (%q, version %d), want (%q, version %d)", addr, value, version, wantValue, wantVersion)
			}
		}
	}

	waitConverged("address-1", 1)

	// the service moves: the seed increments the version and the replicas follow it
	h.set("address-2")
	waitConverged("address-2", 2)
}

// LLW: a replica keeps the newest version, whatever the order of the gossip messages
func TestE2ELastWriterWins(t *testing.T) {
	startCluster(t)
	const key = "llw-key"
	replica := cluster[replica1Addr]
	sender := id.New()

	steps := []struct {
		name        string
		clock       int
		pipeline    []vvector.VersionVectorMessage
		wantValue   string
		wantVersion int
	}{
		{"first version is stored", 1,
			[]vvector.VersionVectorMessage{pair(key, "five", 5)}, "five", 5},
		{"older version is rejected", 2,
			[]vvector.VersionVectorMessage{pair(key, "three", 3)}, "five", 5},
		{"same version is ignored (concurrent)", 3,
			[]vvector.VersionVectorMessage{pair(key, "other-five", 5)}, "five", 5},
		{"newer version wins", 4,
			[]vvector.VersionVectorMessage{pair(key, "seven", 7)}, "seven", 7},
		{"old clock from the same replica is ignored (termination map)", 4,
			[]vvector.VersionVectorMessage{pair(key, "nine", 9)}, "seven", 7},
		{"pipelined LLW keeps the newest entry of the pipeline", 5,
			[]vvector.VersionVectorMessage{pair(key, "eight", 8), pair(key, "ten", 10), pair(key, "nine", 9)}, "ten", 10},
	}

	// the replica applies the message before sending the ack, so the store can be checked right after
	for _, step := range steps {
		if ack := sendGossip(t, replica.addr, sender, step.clock, step.pipeline); ack != 1 {
			t.Errorf("%s: got ack %d, want 1", step.name, ack)
		}
		value, version, _ := replica.get(key)
		if value != step.wantValue || version != step.wantVersion {
			t.Errorf("%s: got (%q, %d), want (%q, %d)", step.name, value, version, step.wantValue, step.wantVersion)
		}
	}
}

// SWIM failure detection: a node joins, crashes, and the cluster detects it through the
// ping and the indirect ping. A removed node is deleted from the list by the node that
// detected it, and marked REMOVED on the others: in both cases nobody pings it anymore.
func TestE2ESWIMRemovesACrashedNode(t *testing.T) {
	startCluster(t)
	seed := cluster[seedAddr].manager

	// a fake node that joins the cluster and answers every message with an ack
	fake := newFakeNode(t, "127.0.0.1:0")
	join, _ := swim.NewProtocolMarshaler().MarshalJoinMessage(fake.host, fake.port)
	conn, err := net.DialTimeout("tcp", seedAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write(join)
	conn.Read(make([]byte, 1024))
	conn.Close()

	if !eventually(5*time.Second, func() bool { return seed.GetClusterLen() == 3 }) {
		t.Fatalf("the fake node did not join: the seed has %d nodes, want 3", seed.GetClusterLen())
	}

	// while it answers, the node is pinged and stays in the cluster
	time.Sleep(3 * time.Second)
	if pings := fake.pings(); pings == 0 {
		t.Fatal("the alive node was never pinged")
	}

	// the node crashes, and gets some time to be detected
	fake.close()
	time.Sleep(8 * time.Second)

	// the same address comes back: if a node still considered it ALIVE or
	// SUSPICIOUS it would ping it
	restarted := newFakeNode(t, net.JoinHostPort(fake.host, fake.port))
	time.Sleep(4 * time.Second)
	if pings := restarted.pings(); pings != 0 {
		t.Errorf("the crashed node is still pinged (%d pings): it was not removed", pings)
	}

	// the real replicas are alive: the seed still gossips to both of them
	h := startHeartbeat(seedAddr, "svc-after-failure", "10.0.0.9")
	defer h.Stop()
	for _, addr := range []string{replica1Addr, replica2Addr} {
		var got string
		ok := eventually(20*time.Second, func() bool {
			got, _ = client.NewClientGet(addr).Get([]byte("svc-after-failure"))
			return got == "10.0.0.9"
		})
		if !ok {
			t.Errorf("%s did not receive the gossip after the failure: got %q", addr, got)
		}
	}
}

// fakeNode is a node that answers every message with an ack and counts the pings
type fakeNode struct {
	host, port string
	listener   net.Listener
	lock       sync.Mutex
	pingCount  int
}

func newFakeNode(t *testing.T, addr string) *fakeNode {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	f := &fakeNode{listener: listener}
	f.host, f.port, _ = net.SplitHostPort(listener.Addr().String())
	ack, _ := swim.NewProtocolMarshaler().MarshalAckMessage(1)

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			data := make([]byte, 5040)
			n, _ := conn.Read(data)

			var message map[string]any
			json.Unmarshal(data[:n], &message)
			if message["type"] == "ping" {
				f.lock.Lock()
				f.pingCount++
				f.lock.Unlock()
			}

			conn.Write(ack)
			conn.Close()
		}
	}()

	return f
}

func (f *fakeNode) pings() int {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.pingCount
}

func (f *fakeNode) close() { f.listener.Close() }
