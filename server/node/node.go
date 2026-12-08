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

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"knucklesdb/consensus"
	"knucklesdb/store"
	"knucklesdb/swim"
	"knucklesdb/vvector"
	"knucklesdb/wal"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	id "github.com/google/uuid"
)

type Replica struct {
	replicaID            id.UUID
	host, port           string
	kMap                 *store.KnucklesMap
	protocolMessages     SwimProtocolMessages
	timeoutTime          time.Duration
	swimMarshaler        *swim.ProtocolMarshaer
	clusterJoiner        *swim.ClusterManager
	logger               *wal.ErrorsLogger
	infoLogger           *wal.InfoLogger
	swimGossip           *swim.Dissemination
	gossipConsensus      *consensus.Gossip
	versionVectorUtils   *vvector.DataVersioning
	syncronizer          *sync.WaitGroup
}

type SwimProtocolMessages struct {
	PiggyBackMsg        swim.PiggyBackMessage
	FailureDetectionMsg swim.DetectionMessage
	JoinRequest         swim.JoinMessage
	SpreadedList        swim.MembershipListMessage
	NodeUpdate          swim.SWIMUpdateMessage
}

type Message struct {
	MethodType string `json:"type"`
	Key        []byte `json:"key"`
	Value      []byte `json:"value,omitempty"`
}

func NewReplica(host, port string, uuid id.UUID, dbMap *store.KnucklesMap, timeout time.Duration,
	marshaler *swim.ProtocolMarshaer, clusterData *swim.ClusterManager, errLogger *wal.ErrorsLogger,
	infosLog *wal.InfoLogger, dissemination *swim.Dissemination, gossip *consensus.Gossip,
	versionVector *vvector.DataVersioning, syncronizer *sync.WaitGroup) *Replica {
	return &Replica{
		replicaID:          uuid,
		host:               host,
		port:               port,
		kMap:               dbMap,
		timeoutTime:        timeout,
		swimMarshaler:      marshaler,
		clusterJoiner:      clusterData,
		logger:             errLogger,
		infoLogger:         infosLog,
		swimGossip:         dissemination,
		gossipConsensus:    gossip,
		versionVectorUtils: versionVector,
		syncronizer:        syncronizer,
	}
}

func (r *Replica) Start() {
	ln, err := net.Listen("tcp", net.JoinHostPort(r.host, r.port))
	if err != nil {
		// without a listener the replica can't work
		r.logger.ReportError(err)
		os.Exit(1)
	}

	r.infoLogger.ReportInfo("Server Listening")

	// make possibile the Join
	r.syncronizer.Done()
	r.infoLogger.ReportInfo("Done!")
	for {
		conn, err := ln.Accept()

		if err != nil {
			r.logger.ReportError(err)
			continue
		}

		r.serveRequest(conn)
	}
}

func (r *Replica) serveRequest(conn net.Conn) {
	var (
		buffer []byte
		msg    = &Message{}
		ctx    = context.Background()
	)

	_, cancel := context.WithDeadline(ctx, time.Time{}.Add(10*time.Second))
	defer cancel()

	buffer = make([]byte, 5040)
	n, err := conn.Read(buffer)
	if err != nil {
		r.logger.ReportError(err)
	}

	if err := json.Unmarshal(buffer[:n], msg); err != nil {
		r.logger.ReportError(err)
	} else {
		switch msg.MethodType {
		case "swim-update", "ping", "piggyback", "membership":
			r.handleSWIMProtocolConnection(conn, buffer, msg.MethodType, n)
		case "set", "get":
			go r.handleConnection(conn, msg)
		case "join":
			r.handleJoinMembershipMessage(conn, buffer, n)
		case "gossip":
			r.handleConsensusAgreementMessage(conn, buffer, n)
		default:
			toSend, _ := json.Marshal(map[string]string{
				"error": "Illegal Method Type",
			})
			conn.Write(toSend)
		}
	}
}

func (r *Replica) handleConnection(conn net.Conn, message *Message) {
	var (
		getErr          error
		value           []byte
		responsePayload []byte
	)

	defer conn.Close()

	switch message.MethodType {
	case "set":
		r.kMap.Set(message.Key, message.Value, 0, true)
		responsePayload, _ = json.Marshal(map[string]string{
			"ack": "1",
		})
	case "get":
		if getErr, value, _ = r.kMap.Get(message.Key); getErr != nil {
			responsePayload, _ = json.Marshal(map[string]string{
				"ack": getErr.Error(),
			})
		} else {
			responsePayload, _ = json.Marshal(map[string]string{
				"ack": string(value),
			})
		}
	}

	conn.Write(responsePayload)
}

func (r *Replica) handleSWIMProtocolConnection(conn net.Conn, buffer []byte, methodType string, countBuffer int) {
	defer conn.Close()

	switch methodType {
	case "membership":
		r.HandleSWIMMembershipList(conn, buffer, countBuffer)
	case "ping":
		r.HandlePingSWIMMessage(conn)
	case "piggyback":
		r.HandlePiggyBackSWIMMessage(conn, buffer, countBuffer)
	case "swim-update":
		r.HandleSWIMGossipMessage(conn, buffer, countBuffer)
	}
}

func (r *Replica) HandlePingSWIMMessage(conn net.Conn) {
	r.infoLogger.ReportInfo("Ping Message Arrived")
	jsonAckValueToSend, err := r.swimMarshaler.MarshalAckMessage(1)
	if err != nil {
		r.logger.ReportError(err)
	}
	conn.Write(jsonAckValueToSend)
}

func (r *Replica) HandlePiggyBackSWIMMessage(conn net.Conn, buffer []byte, bufferLength int) {
	r.infoLogger.ReportInfo("PiggyBack Message Arrived")

	if err := json.Unmarshal(buffer[:bufferLength], &r.protocolMessages.PiggyBackMsg); err != nil {
		r.logger.ReportError(err)
	}

	connHelper, err := net.DialTimeout("tcp", r.protocolMessages.PiggyBackMsg.TargetNode, r.timeoutTime)

	if err != nil {
		r.logger.ReportError(err)
		jsonValueNeg, _ := r.swimMarshaler.MarshalAckMessage(0)
		conn.Write(jsonValueNeg)
		return
	}
	defer connHelper.Close()

	// the ping to the target and its ack must complete within the timeout
	connHelper.SetDeadline(time.Now().Add(r.timeoutTime))

	jsonEncodedPing, err := r.swimMarshaler.MarshalPing()
	if err != nil {
		r.logger.ReportError(err)
	}

	connHelper.Write(jsonEncodedPing)

	// wait for the ack of the target node
	targetReply := make([]byte, 2040)
	if _, err := connHelper.Read(targetReply); err != nil {
		// f the piggyback transmission to the target node times out,
		// I must send a message to the parent node containing a negative acknowledgment (ACK) with a value of 0.
		jsonValueNeg, _ := r.swimMarshaler.MarshalAckMessage(0)
		conn.Write(jsonValueNeg)
	} else {
		jsonValuePos, _ := r.swimMarshaler.MarshalAckMessage(1)
		conn.Write(jsonValuePos)
	}
}

func (r *Replica) HandleSWIMGossipMessage(conn net.Conn, buffer []byte, bufferLength int) {
	if err := json.Unmarshal(buffer[:bufferLength], &r.protocolMessages.NodeUpdate); err != nil {
		r.logger.ReportError(err)
		return
	}

	r.infoLogger.ReportInfo("SWIM Node Update Arrived via Gossip")

	node := swim.NewNode(r.protocolMessages.NodeUpdate.NodeAddress, r.protocolMessages.NodeUpdate.NodeListenPort, r.protocolMessages.NodeUpdate.NodeStatus)
	if different := r.swimGossip.IsUpdateDifferent(node); different {
		r.swimGossip.MergeUpdates(node)
		fanoutList := r.clusterJoiner.SetFanoutList()
		r.infoLogger.ReportInfo("SWIM FANOUT FOR SPREADING UPDATES")
		go r.swimGossip.SpreadMembershipListUpdates(fanoutList, node)

		jsonAck, _ := r.swimMarshaler.MarshalAckMessage(1)
		conn.Write(jsonAck)
	} else {
		jsonAck, _ := r.swimMarshaler.MarshalAckMessage(0)
		conn.Write(jsonAck)
	}
}

func (r *Replica) HandleSWIMMembershipList(conn net.Conn, buffer []byte, bufferLength int) {
	var (
		seed       bool = true
		fanoutList []string
	)

	if err := json.Unmarshal(buffer[:bufferLength], &r.protocolMessages.SpreadedList); err != nil {
		r.logger.ReportError(err)
		return
	}

	r.infoLogger.ReportInfo("Broadcast MembershipList Arrived")

	decodedMembershipList := r.swimGossip.TransformMembershipList(r.protocolMessages.SpreadedList)
	if isDifferent := r.swimGossip.IsMembershipListDifferent(decodedMembershipList); isDifferent {
		r.swimGossip.MergeMembershipList(decodedMembershipList)

		fmt.Printf("Sender Address -----> %s \n", r.protocolMessages.SpreadedList.SenderAddr)
		if result := r.clusterJoiner.CheckIfFanoutIsPossible(r.protocolMessages.SpreadedList.SenderAddr, net.JoinHostPort(r.host, r.port)); result {
			r.infoLogger.ReportInfo("FANOUT possible")
			fanoutList = r.clusterJoiner.SetFanoutList()
			for r.checkFanoutList(r.protocolMessages.SpreadedList.SenderAddr, fanoutList) {
				fanoutList = r.clusterJoiner.SetFanoutList()
			}

			fmt.Println("Fanout List: ")
			for _, node := range fanoutList {
				fmt.Printf("%s", node)
			}

			if r.port != "5050" {
				seed = false
			}

			go r.swimGossip.SpreadMembershipList(decodedMembershipList, fanoutList, seed)
		} else {
			r.infoLogger.ReportInfo("FANOUT not possible")
		}

		jsonAck, _ := r.swimMarshaler.MarshalAckMessage(1)
		conn.Write(jsonAck)
	} else {
		jsonAck, _ := r.swimMarshaler.MarshalAckMessage(0)
		conn.Write(jsonAck)
	}
}

func (r *Replica) checkFanoutList(remoteAddr string, calculatedAddrs []string) bool {
	var result bool

	for _, fanoutNode := range calculatedAddrs {
		switch {
		case remoteAddr == fanoutNode, fanoutNode == net.JoinHostPort(r.host, r.port), fanoutNode == "127.0.0.1:5050":
			result = true
		}
	}

	return result
}

func (r *Replica) handleJoinMembershipMessage(conn net.Conn, buffer []byte, bufferLength int) {
	r.infoLogger.ReportInfo("Join Message Arrived")

	json.Unmarshal(buffer[:bufferLength], &r.protocolMessages.JoinRequest)
	converted, err := strconv.Atoi(r.protocolMessages.JoinRequest.ListenPort)
	if err != nil {
		bytes, _ := json.Marshal(map[string]any{
			"error": "Malformed Listen Port",
		})
		conn.Write(bytes)
	} else {
		r.clusterJoiner.JoinCluster(r.protocolMessages.JoinRequest.IPAddr, converted)
		toSend, _ := r.swimMarshaler.MarshalAckMessage(1)
		conn.Write(toSend)
	}

	conn.Close()
}

func (r *Replica) handleConsensusAgreementMessage(conn net.Conn, messageBuffer []byte, messageBufferLength int) {
	defer conn.Close()

	// local copy: the goroutine below reads it after the next message arrives
	var versionVectorMessage consensus.PipelinedMessage

	r.infoLogger.ReportInfo("Consensus Message Arrived")

	// unmarshal the message received by peers via gossip.
	if err := json.Unmarshal(messageBuffer[:messageBufferLength], &versionVectorMessage); err != nil {
		r.logger.ReportError(err)
	}


	r.infoLogger.ReportInfo(versionVectorMessage.RemoteAddr)

	ackMessage, _ := r.swimMarshaler.MarshalAckMessage(1)

	ok, clock := r.gossipConsensus.SearchReplica(versionVectorMessage.ReplicaUUID)

	// new message from nodes: the first one from the replica (not present in the
	// termination hash map) or one with a more recent clock
	if !ok || clock < versionVectorMessage.LogicalClock {
		r.infoLogger.ReportInfo("New Message From Replica Arrived")
		// process the message
		// and then forward the message
		r.gossipConsensus.AddReplicaInTerminationMap(versionVectorMessage.ReplicaUUID, versionVectorMessage.LogicalClock)
		// performing a LLW between the received pipeline of messages
		versionVectorMessage.Pipeline = r.gossipConsensus.PipelinedLLW(versionVectorMessage.Pipeline)

		// perfoming a LLW between the received pipeline and the memory content.
		r.performLLW(versionVectorMessage.Pipeline)

		// start a new gossip round
		go func() {
			var fanoutList []string

			_, cancel := context.WithCancel(context.Background())
			defer cancel()

			if r.clusterJoiner.GetClusterLen() == 2 {
				return
			}

			fanoutList = r.clusterJoiner.SetFanoutList()
			for r.checkFanoutList(versionVectorMessage.RemoteAddr, fanoutList) {
				fanoutList = r.clusterJoiner.SetFanoutList()
			}

			for nodeIndex := range fanoutList {
				r.gossipConsensus.Send(fanoutList[nodeIndex], messageBuffer[:messageBufferLength])
			}
		}()
	} else {
		r.infoLogger.ReportInfo("Ignoring Message from Replica")
	}

	// the sender waits for the ack in every case, also for the first message
	conn.Write(ackMessage)
}

func (r *Replica) performLLW(pipeline []vvector.VersionVectorMessage) {
	fmt.Printf("Pipeline Length: %d", len(pipeline))
	for pipelineNodeIndex := range pipeline {
		err, _, inMemoryVersion := r.kMap.Get(pipeline[pipelineNodeIndex].Key)
		r.infoLogger.ReportInfo("Trying to Perform an LLW")
		if err != nil {
			// the value is not in memory, we need to perform the first set
			r.kMap.Set(pipeline[pipelineNodeIndex].Key, pipeline[pipelineNodeIndex].Value, pipeline[pipelineNodeIndex].Version, false)
			r.infoLogger.ReportInfo("Added a New Entry in Memory")
		} else {
			// if the value is already in the buffer pool we need to confront the
			// versions to get a correct LLW.
			r.infoLogger.ReportInfo("Update Entry Already Present in the Systems")
			r.versionVectorUtils.CompareAndUpdateVersions(pipeline[pipelineNodeIndex], inMemoryVersion)
			switch r.versionVectorUtils.Order {
			case vvector.HAPPENS_AFTER:
				// if the received version is greater then update the memorized version
				// otherwise the memorized version is more updated.
				r.kMap.Set(pipeline[pipelineNodeIndex].Key, pipeline[pipelineNodeIndex].Value, pipeline[pipelineNodeIndex].Version, false)
			}
		}
	}
}