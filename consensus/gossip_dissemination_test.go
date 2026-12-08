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

package consensus_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"knucklesdb/consensus"
	"knucklesdb/vvector"
	"knucklesdb/wal"
	"net"
	"sync"
	"testing"
	"time"

	id "github.com/google/uuid"
)

/* ------------------------------------------------------------------ helpers */

func newTestGossip(timeout time.Duration) (*consensus.Gossip, *consensus.InfectionBuffer, id.UUID) {
	buffer := consensus.NewInfectionBuffer(vvector.NewVersionVectorMarshaler(), wal.NewErrorsLogger())
	uuid := id.New()
	gossip := consensus.NewGossip("127.0.0.1", "6000", buffer, uuid, timeout, wal.NewInfoLogger(), wal.NewErrorsLogger())
	return gossip, buffer, uuid
}

func entry(key string, version int) vvector.VersionVectorMessage {
	return vvector.VersionVectorMessage{Key: []byte(key), Value: []byte(fmt.Sprintf("%s-v%d", key, version)), Version: version}
}

func show(pipeline []vvector.VersionVectorMessage) string {
	out := "["
	for _, e := range pipeline {
		out += fmt.Sprintf(" (%s,%d)", e.Key, e.Version)
	}
	return out + " ]"
}

func keysOf(pipeline []vvector.VersionVectorMessage) string {
	out := "["
	for _, e := range pipeline {
		out += " " + string(e.Key)
	}
	return out + " ]"
}

// writes the entries through the infection channel, as the store does, and waits
// until the reader goroutine has moved all of them into the buffer.
func writeEntries(t *testing.T, buffer *consensus.InfectionBuffer, from, to int) {
	t.Helper()
	before := buffer.Len()
	for i := from; i < to; i++ {
		buffer.WriteInfection(consensus.NewEntry([]byte(fmt.Sprintf("e%d", i)), []byte("value"), i))
	}
	waitFor(t, 2*time.Second, func() bool { return buffer.Len() == before+(to-from) })
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached before the timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

/* ------------------------------------------------------------ pipelined LLW */

func TestPipelinedLLW(t *testing.T) {
	tests := []struct {
		name     string
		pipeline []vvector.VersionVectorMessage
		want     string
	}{
		{
			"older entry before the newer one is removed",
			[]vvector.VersionVectorMessage{entry("foo", 1), entry("bar", 3), entry("mock", 50), entry("foo", 3)},
			"[ (bar,3) (mock,50) (foo,3) ]",
		},
		{
			"older entry after the newer one is removed",
			[]vvector.VersionVectorMessage{entry("foo", 3), entry("bar", 3), entry("foo", 1)},
			"[ (foo,3) (bar,3) ]",
		},
		{
			"same key and same version is kept only once",
			[]vvector.VersionVectorMessage{entry("a", 2), entry("a", 2), entry("b", 1)},
			"[ (a,2) (b,1) ]",
		},
		{
			"many versions of the same key keep only the newest",
			[]vvector.VersionVectorMessage{entry("k", 4), entry("k", 9), entry("k", 1), entry("k", 7), entry("k", 2)},
			"[ (k,9) ]",
		},
		{
			"pipeline without duplicates is unchanged",
			[]vvector.VersionVectorMessage{entry("a", 1), entry("b", 1), entry("c", 1)},
			"[ (a,1) (b,1) (c,1) ]",
		},
		{
			"empty pipeline",
			nil,
			"[ ]",
		},
	}

	gossip, _, _ := newTestGossip(time.Second)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := show(gossip.PipelinedLLW(tt.pipeline)); got != tt.want {
				t.Errorf("%s: got %s, want %s", show(tt.pipeline), got, tt.want)
			}
		})
	}
}

// the value travels together with the winning version
func TestPipelinedLLWKeepsTheValueOfTheNewestVersion(t *testing.T) {
	gossip, _, _ := newTestGossip(time.Second)
	pipeline := []vvector.VersionVectorMessage{
		{Key: []byte("svc"), Value: []byte("old-address"), Version: 1},
		{Key: []byte("svc"), Value: []byte("new-address"), Version: 2},
	}

	reduced := gossip.PipelinedLLW(pipeline)

	if len(reduced) != 1 || string(reduced[0].Value) != "new-address" {
		t.Errorf("got %v, want only svc=new-address", reduced)
	}
}

/* ---------------------------------------------------------- infection buffer */

// the gossip starts only with at least 5 entries, and spreads them in batches of 5, in arrival order
func TestInfectionBufferBatchesOfFive(t *testing.T) {
	gossip, buffer, _ := newTestGossip(time.Second)
	go buffer.ReadInfectionToSpread()

	writeEntries(t, buffer, 0, 4)
	if gossip.IsBufferEmpty() {
		t.Fatal("4 entries: the gossip must not start yet")
	}

	writeEntries(t, buffer, 4, 12)
	if !gossip.IsBufferEmpty() {
		t.Fatal("12 entries: the gossip must start")
	}

	batches := []struct {
		want     string
		leftOver int
	}{
		{"[ e0 e1 e2 e3 e4 ]", 7},
		{"[ e5 e6 e7 e8 e9 ]", 2},
	}
	for _, b := range batches {
		if got := keysOf(gossip.PrepareBuffer()); got != b.want {
			t.Errorf("batch: got %s, want %s", got, b.want)
		}
		if buffer.Len() != b.leftOver {
			t.Errorf("entries left: got %d, want %d", buffer.Len(), b.leftOver)
		}
	}

	if gossip.IsBufferEmpty() {
		t.Error("2 entries left: the gossip must not start")
	}
}

// a batch already taken must not change when new entries arrive in the buffer
func TestInfectionBufferBatchIsACopy(t *testing.T) {
	gossip, buffer, _ := newTestGossip(time.Second)
	go buffer.ReadInfectionToSpread()

	writeEntries(t, buffer, 0, 7)
	batch := gossip.PrepareBuffer()

	writeEntries(t, buffer, 7, 20)

	if got := keysOf(batch); got != "[ e0 e1 e2 e3 e4 ]" {
		t.Errorf("the batch changed after new writes: got %s", got)
	}
	if got := keysOf(gossip.PrepareBuffer()); got != "[ e5 e6 e7 e8 e9 ]" {
		t.Errorf("second batch: got %s, want [ e5 e6 e7 e8 e9 ]", got)
	}
}

// writers (the store) and the reader (the anti-entropy) work at the same time:
// every entry must be spread exactly once. Run with -race to also check the locks.
func TestInfectionBufferConcurrentWritesAndBatches(t *testing.T) {
	const writers, entriesPerWriter = 4, 50

	gossip, buffer, _ := newTestGossip(time.Second)
	go buffer.ReadInfectionToSpread()

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < entriesPerWriter; i++ {
				buffer.WriteInfection(consensus.NewEntry([]byte(fmt.Sprintf("w%d-%d", w, i)), []byte("value"), 1))
			}
		}(w)
	}

	seen := make(map[string]int)
	deadline := time.Now().Add(5 * time.Second)
	for len(seen) < writers*entriesPerWriter && time.Now().Before(deadline) {
		for _, e := range gossip.PrepareBuffer() {
			seen[string(e.Key)]++
		}
	}
	wg.Wait()

	if len(seen) != writers*entriesPerWriter {
		t.Fatalf("spread %d different entries, want %d", len(seen), writers*entriesPerWriter)
	}
	for key, count := range seen {
		if count != 1 {
			t.Errorf("entry %s spread %d times, want 1", key, count)
		}
	}
}

/* ----------------------------------------------------- gossip message format */

// every gossip round carries the replica UUID and a logical clock that grows by one
func TestMarshalPipelineIncrementsTheLogicalClock(t *testing.T) {
	gossip, _, uuid := newTestGossip(time.Second)
	batch := []vvector.VersionVectorMessage{entry("a", 1), entry("b", 2)}

	for wantClock := 1; wantClock <= 3; wantClock++ {
		encoded, err := gossip.MarshalPipeline(batch)
		if err != nil {
			t.Fatal(err)
		}

		var message consensus.PipelinedMessage
		if err := json.Unmarshal(encoded, &message); err != nil {
			t.Fatal(err)
		}

		if message.MessageType != "gossip" || message.RemoteAddr != "127.0.0.1:6000" || message.ReplicaUUID != uuid {
			t.Errorf("wrong header: type %q, remote_addr %q, uuid %s", message.MessageType, message.RemoteAddr, message.ReplicaUUID)
		}
		if message.LogicalClock != wantClock {
			t.Errorf("clock: got %d, want %d", message.LogicalClock, wantClock)
		}
		if show(message.Pipeline) != show(batch) {
			t.Errorf("pipeline: got %s, want %s", show(message.Pipeline), show(batch))
		}
	}
}

// the termination map remembers the last clock received from each replica
func TestTerminationMap(t *testing.T) {
	gossip, _, _ := newTestGossip(time.Second)
	replica := id.New()

	if ok, _ := gossip.SearchReplica(replica); ok {
		t.Fatal("unknown replica found in the termination map")
	}

	gossip.AddReplicaInTerminationMap(replica, 3)
	if ok, clock := gossip.SearchReplica(replica); !ok || clock != 3 {
		t.Errorf("got (%v, %d), want (true, 3)", ok, clock)
	}

	gossip.AddReplicaInTerminationMap(replica, 4)
	if _, clock := gossip.SearchReplica(replica); clock != 4 {
		t.Errorf("got clock %d, want 4", clock)
	}

	if ok, _ := gossip.SearchReplica(id.New()); ok {
		t.Error("a different replica must not be found")
	}
}

/* ------------------------------------------------------------- network send */

// starts a fake replica; answer decides what it does with each message
func fakeReplica(t *testing.T, answer func(net.Conn)) (string, chan []byte) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	received := make(chan []byte, 10)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			data := make([]byte, 5040)
			n, _ := conn.Read(data)
			received <- data[:n]
			answer(conn)
		}
	}()

	return listener.Addr().String(), received
}

func TestSendDeliversTheMessage(t *testing.T) {
	address, received := fakeReplica(t, func(conn net.Conn) {
		conn.Write([]byte(`{"ack":1}`))
		conn.Close()
	})
	gossip, _, _ := newTestGossip(time.Second)
	message, _ := gossip.MarshalPipeline([]vvector.VersionVectorMessage{entry("a", 1)})

	gossip.Send(address, message)

	select {
	case got := <-received:
		if !bytes.Equal(got, message) {
			t.Errorf("got %s, want %s", got, message)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the fake replica received nothing")
	}
}

// a replica that never answers must not block the gossip forever
func TestSendDoesNotHangWithoutAck(t *testing.T) {
	var silent []net.Conn
	var lock sync.Mutex
	t.Cleanup(func() {
		lock.Lock()
		defer lock.Unlock()
		for _, c := range silent {
			c.Close()
		}
	})

	address, _ := fakeReplica(t, func(conn net.Conn) {
		lock.Lock()
		defer lock.Unlock()
		silent = append(silent, conn) // keep the connection open, never answer
	})
	gossip, _, _ := newTestGossip(300 * time.Millisecond)

	start := time.Now()
	gossip.Send(address, []byte(`{"type":"gossip"}`))

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Send took %v with a 300ms timeout", elapsed)
	}
}

func TestSendToADeadReplicaReturns(t *testing.T) {
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	address := listener.Addr().String()
	listener.Close()

	gossip, _, _ := newTestGossip(300 * time.Millisecond)

	start := time.Now()
	gossip.Send(address, []byte(`{"type":"gossip"}`))

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Send took %v to a dead replica", elapsed)
	}
}
