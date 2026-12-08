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

// These tests are inside the swim package, so they can look at the membership list.
package swim

import (
	"encoding/json"
	"fmt"
	"knucklesdb/wal"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

const testTimeout = 300 * time.Millisecond

/* ------------------------------------------------------------------ helpers */

type testSWIM struct {
	cluster  *Cluster
	gossip   *Dissemination
	manager  *ClusterManager
	detector *SWIMFailureDetector
}

func newTestSWIM(nodes ...*Node) *testSWIM {
	cluster := NewCluster()
	cluster.clusterMetadata = append(cluster.clusterMetadata, nodes...)

	marshaler := NewProtocolMarshaler()
	gossip := NewDissemination("127.0.0.1", "7000", testTimeout, wal.NewInfoLogger(), wal.NewErrorsLogger(), cluster, marshaler)
	manager := NewClusterManager(&sync.WaitGroup{}, cluster, wal.NewErrorsLogger(), gossip)
	detector := NewSWIMFailureDetector(manager, cluster, marshaler, 2, time.Second, testTimeout, wal.NewInfoLogger(), wal.NewErrorsLogger(), gossip)

	return &testSWIM{cluster: cluster, gossip: gossip, manager: manager, detector: detector}
}

// returns the status of the node and whether it is still in the membership list
func (s *testSWIM) status(host string, port int) (int, bool) {
	s.cluster.mutex.RLock()
	defer s.cluster.mutex.RUnlock()
	for _, node := range s.cluster.clusterMetadata {
		if node.nodeAddress == host && node.nodeListenPort == port {
			return node.nodeStatus, true
		}
	}
	return 0, false
}

func (s *testSWIM) size() int {
	s.cluster.mutex.RLock()
	defer s.cluster.mutex.RUnlock()
	return len(s.cluster.clusterMetadata)
}

// fakeNode is a node that answers every message with the given ack,
// and records the type of the messages it receives.
type fakeNode struct {
	host     string
	port     int
	listener net.Listener
	lock     sync.Mutex
	messages []map[string]any
}

func newFakeNode(t *testing.T, ack int) *fakeNode {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	f := &fakeNode{host: "127.0.0.1", port: listener.Addr().(*net.TCPAddr).Port, listener: listener}
	reply, _ := NewProtocolMarshaler().MarshalAckMessage(ack)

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
			f.lock.Lock()
			f.messages = append(f.messages, message)
			f.lock.Unlock()

			conn.Write(reply)
			conn.Close()
		}
	}()

	return f
}

func (f *fakeNode) addr() string { return net.JoinHostPort(f.host, strconv.Itoa(f.port)) }

func (f *fakeNode) node() *Node { return NewNode(f.host, f.port, STATUS_ALIVE) }

// returns the messages of the given type received by the fake node
func (f *fakeNode) received(messageType string) []map[string]any {
	f.lock.Lock()
	defer f.lock.Unlock()
	var out []map[string]any
	for _, m := range f.messages {
		if m["type"] == messageType {
			out = append(out, m)
		}
	}
	return out
}

// a port where nobody is listening: a crashed node
func deadPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return port
}

// a node that accepts the connection but never answers: a frozen node
func silentPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var lock sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		listener.Close()
		lock.Lock()
		defer lock.Unlock()
		for _, c := range open {
			c.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			lock.Lock()
			open = append(open, conn)
			lock.Unlock()
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

/* ---------------------------------------------------------- membership list */

func TestIsSeedFillsTheSeedAddress(t *testing.T) {
	s := newTestSWIM()

	isSeed, err := s.manager.IsSeed("127.0.0.1", 5051)
	if err != nil {
		t.Fatal(err)
	}
	if isSeed {
		t.Error("127.0.0.1:5051 is not the seed of join.yaml")
	}
	// also a node that is not the seed must know the seed address (used by the anti-entropy)
	if got := s.manager.GetSeedNodeInfos(); got != "127.0.0.1:5050" {
		t.Errorf("seed address: got %q, want 127.0.0.1:5050", got)
	}
}

func TestJoinClusterIsIdempotent(t *testing.T) {
	s := newTestSWIM()
	port := deadPort(t)

	s.manager.JoinCluster("127.0.0.1", port)
	s.manager.JoinCluster("127.0.0.1", port)

	if s.size() != 1 {
		t.Errorf("the same node joined twice: got %d nodes, want 1", s.size())
	}
	if status, ok := s.status("127.0.0.1", port); !ok || status != STATUS_ALIVE {
		t.Errorf("joined node: got (status %d, present %v), want ALIVE", status, ok)
	}
}

func TestTransformMembershipList(t *testing.T) {
	s := newTestSWIM()
	message := MembershipListMessage{List: []MembershipEntry{
		{NodeAddress: "127.0.0.1", NodeListenPort: "5051", NodeStatus: STATUS_ALIVE},
		{NodeAddress: "10.0.0.2", NodeListenPort: "6000", NodeStatus: STATUS_SUSPICIOUS},
	}}

	nodes := s.gossip.TransformMembershipList(message)

	if len(nodes) != 2 ||
		*nodes[0] != (Node{"127.0.0.1", 5051, STATUS_ALIVE}) ||
		*nodes[1] != (Node{"10.0.0.2", 6000, STATUS_SUSPICIOUS}) {
		t.Errorf("got %v %v", *nodes[0], *nodes[1])
	}
}

func TestMergeMembershipListAddsOnlyNewNodes(t *testing.T) {
	s := newTestSWIM(NewNode("127.0.0.1", 5051, STATUS_ALIVE))
	received := []*Node{
		NewNode("127.0.0.1", 5051, STATUS_ALIVE),
		NewNode("127.0.0.1", 5052, STATUS_ALIVE),
		NewNode("127.0.0.1", 5053, STATUS_ALIVE),
	}

	if !s.gossip.IsMembershipListDifferent(received) {
		t.Fatal("the received list has 2 new nodes: it must be different")
	}

	s.gossip.MergeMembershipList(received)
	if s.size() != 3 {
		t.Fatalf("after the merge: got %d nodes, want 3", s.size())
	}

	// merging the same list again changes nothing
	if s.gossip.IsMembershipListDifferent(received) {
		t.Error("the same list must not be different anymore")
	}
	s.gossip.MergeMembershipList(received)
	if s.size() != 3 {
		t.Errorf("after the second merge: got %d nodes, want 3", s.size())
	}
}

// a node is identified by address AND port: on localhost all nodes share the address
func TestMergeUpdatesChangesOnlyTheUpdatedNode(t *testing.T) {
	s := newTestSWIM(
		NewNode("127.0.0.1", 5051, STATUS_ALIVE),
		NewNode("127.0.0.1", 5052, STATUS_ALIVE),
		NewNode("10.0.0.1", 5052, STATUS_ALIVE),
	)

	s.gossip.MergeUpdates(NewNode("127.0.0.1", 5052, STATUS_REMOVED))

	want := []struct {
		host   string
		port   int
		status int
	}{
		{"127.0.0.1", 5051, STATUS_ALIVE},   // same address, other port
		{"127.0.0.1", 5052, STATUS_REMOVED}, // the updated node
		{"10.0.0.1", 5052, STATUS_ALIVE},    // same port, other address
	}
	for _, w := range want {
		if status, _ := s.status(w.host, w.port); status != w.status {
			t.Errorf("%s:%d: got status %d, want %d", w.host, w.port, status, w.status)
		}
	}
}

func TestIsUpdateDifferent(t *testing.T) {
	s := newTestSWIM(NewNode("127.0.0.1", 5051, STATUS_ALIVE))

	if s.gossip.IsUpdateDifferent(NewNode("127.0.0.1", 5051, STATUS_ALIVE)) {
		t.Error("same status: the update must not be different")
	}
	if !s.gossip.IsUpdateDifferent(NewNode("127.0.0.1", 5051, STATUS_SUSPICIOUS)) {
		t.Error("new status: the update must be different")
	}
	if s.gossip.IsUpdateDifferent(NewNode("127.0.0.1", 9999, STATUS_SUSPICIOUS)) {
		t.Error("unknown node: the update must not be different")
	}
}

func TestDeleteNodeFromCluster(t *testing.T) {
	s := newTestSWIM(
		NewNode("127.0.0.1", 5051, STATUS_ALIVE),
		NewNode("127.0.0.1", 5052, STATUS_ALIVE),
	)

	s.manager.DeleteNodeFromCluster("127.0.0.1", "5051")

	if _, ok := s.status("127.0.0.1", 5051); ok {
		t.Error("5051 is still in the list")
	}
	if _, ok := s.status("127.0.0.1", 5052); !ok {
		t.Error("5052 was deleted too")
	}
}

/* ------------------------------------------------------------------- fanout */

func TestSetFanoutListWithEmptyCluster(t *testing.T) {
	s := newTestSWIM()
	if got := s.manager.SetFanoutList(); len(got) != 0 {
		t.Errorf("empty cluster: got %v, want an empty fanout list", got)
	}
}

func TestSetFanoutList(t *testing.T) {
	tests := []struct {
		clusterSize int
		wantFanout  int
	}{
		{1, 1},
		{3, 1},
		{7, 1},
		{8, 3},
		{20, 3},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d nodes", tt.clusterSize), func(t *testing.T) {
			var nodes []*Node
			members := make(map[string]bool)
			for i := 0; i < tt.clusterSize; i++ {
				nodes = append(nodes, NewNode("127.0.0.1", 6000+i, STATUS_ALIVE))
				members[net.JoinHostPort("127.0.0.1", strconv.Itoa(6000+i))] = true
			}
			s := newTestSWIM(nodes...)

			// the selection is random: repeat it many times
			for round := 0; round < 200; round++ {
				fanout := s.manager.SetFanoutList()
				if len(fanout) != tt.wantFanout {
					t.Fatalf("got %d nodes %v, want %d", len(fanout), fanout, tt.wantFanout)
				}
				selected := make(map[string]bool)
				for _, addr := range fanout {
					if !members[addr] {
						t.Fatalf("%s is not in the cluster", addr)
					}
					if selected[addr] {
						t.Fatalf("%s selected twice in %v", addr, fanout)
					}
					selected[addr] = true
				}
			}
		})
	}
}

/* -------------------------------------------------------- failure detection */

func TestPingAliveNodeStaysAlive(t *testing.T) {
	alive := newFakeNode(t, 1)
	s := newTestSWIM(alive.node())

	s.detector.sendPing(alive.host, alive.port)

	if status, _ := s.status(alive.host, alive.port); status != STATUS_ALIVE {
		t.Errorf("got status %d, want ALIVE", status)
	}
	if len(alive.received("ping")) != 1 {
		t.Errorf("the node received %d pings, want 1", len(alive.received("ping")))
	}
}

func TestPingCrashedNodeBecomesSuspicious(t *testing.T) {
	port := deadPort(t)
	s := newTestSWIM(NewNode("127.0.0.1", port, STATUS_ALIVE))

	s.detector.sendPing("127.0.0.1", port)

	if status, _ := s.status("127.0.0.1", port); status != STATUS_SUSPICIOUS {
		t.Errorf("got status %d, want SUSPICIOUS", status)
	}
}

func TestPingFrozenNodeBecomesSuspicious(t *testing.T) {
	port := silentPort(t)
	s := newTestSWIM(NewNode("127.0.0.1", port, STATUS_ALIVE))

	start := time.Now()
	s.detector.sendPing("127.0.0.1", port)

	if status, _ := s.status("127.0.0.1", port); status != STATUS_SUSPICIOUS {
		t.Errorf("got status %d, want SUSPICIOUS", status)
	}
	if elapsed := time.Since(start); elapsed > 5*testTimeout {
		t.Errorf("the ping took %v with a %v timeout", elapsed, testTimeout)
	}
}

// indirect ping: no helper can reach the target, so the target is removed
func TestPiggyBackRemovesTheNodeWhenNoHelperReachesIt(t *testing.T) {
	helper1, helper2 := newFakeNode(t, 0), newFakeNode(t, 0)
	targetPort := deadPort(t)
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort))
	s := newTestSWIM(NewNode("127.0.0.1", targetPort, STATUS_SUSPICIOUS), helper1.node(), helper2.node())

	s.detector.piggyBack(target)

	if _, ok := s.status("127.0.0.1", targetPort); ok {
		t.Error("the target is still in the membership list")
	}
	// both helpers were asked to ping the target
	for _, helper := range []*fakeNode{helper1, helper2} {
		requests := helper.received("piggyback")
		if len(requests) != 1 || requests[0]["target"] != target {
			t.Errorf("helper %s: got piggyback requests %v, want one for %s", helper.addr(), requests, target)
		}
	}
	if s.size() != 2 {
		t.Errorf("got %d nodes, want the 2 helpers", s.size())
	}
}

// indirect ping: one helper reaches the target, so the target is alive again
func TestPiggyBackKeepsTheNodeWhenAHelperReachesIt(t *testing.T) {
	helperOk, helperKo := newFakeNode(t, 1), newFakeNode(t, 0)
	targetPort := deadPort(t)
	s := newTestSWIM(NewNode("127.0.0.1", targetPort, STATUS_SUSPICIOUS), helperOk.node(), helperKo.node())

	s.detector.piggyBack(net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))

	if status, ok := s.status("127.0.0.1", targetPort); !ok || status != STATUS_ALIVE {
		t.Errorf("got (status %d, present %v), want ALIVE and present", status, ok)
	}
}

// the suspected node is never chosen as one of its own helpers
func TestPiggyBackNeverUsesTheTargetAsHelper(t *testing.T) {
	for round := 0; round < 20; round++ {
		target := newFakeNode(t, 1)
		helper1, helper2 := newFakeNode(t, 0), newFakeNode(t, 0)
		s := newTestSWIM(target.node(), helper1.node(), helper2.node())

		s.detector.piggyBack(target.addr())

		if got := target.received("piggyback"); len(got) != 0 {
			t.Fatalf("round %d: the target received piggyback requests about itself: %v", round, got)
		}
	}
}

func TestPiggyBackWithoutEnoughHelpersChangesNothing(t *testing.T) {
	helper := newFakeNode(t, 0)
	targetPort := deadPort(t)
	s := newTestSWIM(NewNode("127.0.0.1", targetPort, STATUS_SUSPICIOUS), helper.node())

	s.detector.piggyBack(net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))

	if status, ok := s.status("127.0.0.1", targetPort); !ok || status != STATUS_SUSPICIOUS {
		t.Errorf("got (status %d, present %v), want SUSPICIOUS and present", status, ok)
	}
	if got := helper.received("piggyback"); len(got) != 0 {
		t.Errorf("with 1 helper and K=2 nobody should be asked, got %v", got)
	}
}

/* -------------------------------------------------------------- concurrency */

// the membership list is used by the failure detector, the handlers and the gossip
// goroutines at the same time. Run with -race to check the lock.
func TestMembershipListConcurrentAccess(t *testing.T) {
	var nodes []*Node
	for i := 0; i < 10; i++ {
		nodes = append(nodes, NewNode("127.0.0.1", 6000+i, STATUS_ALIVE))
	}
	s := newTestSWIM(nodes...)

	var wg sync.WaitGroup
	run := func(f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				f(i)
			}
		}()
	}

	run(func(i int) { s.gossip.MergeUpdates(NewNode("127.0.0.1", 6000+i%10, i%3)) })
	run(func(i int) { s.detector.changeNodeState("127.0.0.1", strconv.Itoa(6000+i%10), i%3) })
	run(func(i int) { s.manager.SetFanoutList() })
	run(func(i int) { s.manager.GetClusterLen() })
	run(func(i int) { s.gossip.IsUpdateDifferent(NewNode("127.0.0.1", 6000+i%10, 0)) })
	run(func(i int) { s.gossip.MergeMembershipList([]*Node{NewNode("127.0.0.1", 7000+i, STATUS_ALIVE)}) })
	run(func(i int) { s.manager.DeleteNodeFromCluster("127.0.0.1", strconv.Itoa(7000+i)) })
	run(func(i int) { s.gossip.marshalMembershipList(nodes, false) })

	wg.Wait()
}
