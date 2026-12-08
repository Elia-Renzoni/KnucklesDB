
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
*	SIR Gossip Model
* 	In this gossip implementation the status is considered infected only if there are
*	at least 5 updates. To spread the informations among the cluster the algorithm takes
*	the most recent 5 updates and after encoding them in json, spread the updates among the
*	cluster, by doing this the algorithm remove the most recent 5 updates from his local
*	memory structure.
**/
package consensus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"knucklesdb/swim"
	"knucklesdb/vvector"
	"knucklesdb/wal"
	"math"
	"net"
	"time"

	id "github.com/google/uuid"
)

type Gossip struct {
	gossipConn      net.Conn
	replicaHost, replicaPort string
	replicaUUID     id.UUID
	infectionBuffer *InfectionBuffer
	gossipContext   context.Context
	gossipTimeout   time.Duration
	infoLogger      *wal.InfoLogger
	errorLogger     *wal.ErrorsLogger
	terminationMap  map[id.UUID]int
	logicalClock    int
}

func NewGossip(replicaHost, replicaPort string, buffer *InfectionBuffer, uuid id.UUID, timeout time.Duration, logger *wal.InfoLogger, errorLogger *wal.ErrorsLogger) *Gossip {
	return &Gossip{
		replicaHost: replicaHost,
		replicaPort: replicaPort,	
		replicaUUID:     uuid,
		infectionBuffer: buffer,
		gossipContext:   context.Background(),
		gossipTimeout:   timeout,
		infoLogger:      logger,
		errorLogger:     errorLogger,
		terminationMap:  make(map[id.UUID]int),
		logicalClock:    0,
	}
}

func (g *Gossip) Send(address string, gossipMessage []byte) {
	var ackMessage swim.AckMessage

	conn, err := net.DialTimeout("tcp", address, g.gossipTimeout)
	if err != nil {
		g.errorLogger.ReportError(err)
		return
	}
	defer conn.Close()

	// the write and the read of the ack must complete within the timeout
	conn.SetDeadline(time.Now().Add(g.gossipTimeout))

	conn.Write(gossipMessage)

	data := make([]byte, 2024)

	count, err := conn.Read(data)
	if err != nil {
		g.errorLogger.ReportError(errors.New("Gossip Send Failed due to Context Timeout"))
		return
	}
	json.Unmarshal(data[:count], &ackMessage)
}

func (g *Gossip) PrepareBuffer() []vvector.VersionVectorMessage {
	// get the first five entries, removed from the slice
	return g.infectionBuffer.GetFirstFiveEntries()
}

func (g *Gossip) IsBufferEmpty() bool {
	if g.infectionBuffer.Len() >= 5 {
		return true
	}
	return false
}

func (g *Gossip) MarshalPipeline(splittedBuffer []vvector.VersionVectorMessage) ([]byte, error) {
	var (
		marshaledPipeline []byte
		err               error
	)

	g.setLogicalClockForGossipSpreading()

	marshaledPipeline, err = json.Marshal(map[string]any{
		"type":  "gossip",
		"remote_addr": net.JoinHostPort(g.replicaHost, g.replicaPort),
		"uuid":  g.replicaUUID,
		"clock": g.logicalClock,
		"data":  splittedBuffer,
	})

	fmt.Println(string(marshaledPipeline))

	return marshaledPipeline, err
}

func (g *Gossip) setLogicalClockForGossipSpreading() {
	if (g.logicalClock + 1) < math.MaxInt {
		g.logicalClock += 1
	} else {
		g.logicalClock = 1
	}
}

func (g *Gossip) AddReplicaInTerminationMap(uuid id.UUID, clock int) {
	g.terminationMap[uuid] = clock
}

func (g *Gossip) SearchReplica(uuid id.UUID) (bool, int) {
	clock, ok := g.terminationMap[uuid]
	return ok, clock
}

/*
*	@brief this method check if in the received pipelined
*	there are the same hash values. If there are the same
*	keys the method perform a partial LLW between the Pipeline
*	and then between the LLW winner and the memory content.
 */
// PipelinedLLW performs an LLW inside the pipeline: for every key only the most
// updated entry is kept, in its position. It returns the reduced pipeline.
func (g *Gossip) PipelinedLLW(pipeline []vvector.VersionVectorMessage) []vvector.VersionVectorMessage {
	var reducedPipeline []vvector.VersionVectorMessage

	for pipelineNodeIndex := range pipeline {
		isMostUpdated := true

		for innerNodeIndex := range pipeline {
			outerNodeKey := pipeline[pipelineNodeIndex].Key

			if innerNodeIndex != pipelineNodeIndex && bytes.Equal(outerNodeKey, pipeline[innerNodeIndex].Key) {
				// perform a local LLW operation between entries
				outerNodeVersionVector := pipeline[pipelineNodeIndex].Version
				innerNodeVersionVector := pipeline[innerNodeIndex].Version

				// the outer entry is discarded if the same key has a more updated entry
				// (with the same version, only the last entry of the key is kept)
				if innerNodeVersionVector > outerNodeVersionVector ||
					(innerNodeVersionVector == outerNodeVersionVector && innerNodeIndex > pipelineNodeIndex) {
					isMostUpdated = false
				}
			}
		}

		if isMostUpdated {
			reducedPipeline = append(reducedPipeline, pipeline[pipelineNodeIndex])
		}
	}

	return reducedPipeline
}