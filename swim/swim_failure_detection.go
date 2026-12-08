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


/**
*	This module contains the implementation of the SWIM protocol according
*	to the paper called
*   SWIM: Scalable Weakly-consistent Infection-style Process Group Membership Protocol
*   The follow protocol use Round Robin style Algorithm to handle the cluster list.
*   Each swimSchedule time period the goroutine will start a round robin round, during
* 	this round the goroutine will send a ping to the selected node and wait for the ack
*	if the response goes timeout then the parent goroutine will schedule a child one.
*	The child goroutine will handle the piggybacks.
 */
package swim

import (
	"encoding/json"
	"errors"
	"fmt"
	"knucklesdb/wal"
	"math/rand"
	"net"
	"strconv"
	"time"
	_"sync"
)

type SWIMFailureDetector struct {

	// used for the cluster metadata list
	manager *ClusterManager

	nodesList *Cluster

	// message marshaler
	marshaler      *ProtocolMarshaer
	swimMessageAck AckMessage

	// number of the K helper nodes to use
	// during the piggyback session
	kHelperNodes int

	// time for scheduling the swim protocol session
	swimSchedule time.Duration

	// timeout time
	timeoutTime time.Duration

	gossip *Dissemination

	logger *wal.InfoLogger

	errLogger *wal.ErrorsLogger
}

func NewSWIMFailureDetector(manager *ClusterManager, cluster *Cluster, marshaler *ProtocolMarshaer, helperNodes int,
	sleepTime, timeoutBoundaries time.Duration, logger *wal.InfoLogger, errLog *wal.ErrorsLogger,
	gossip *Dissemination) *SWIMFailureDetector {
	return &SWIMFailureDetector{
		manager:      manager,
		nodesList:    cluster,
		marshaler:    marshaler,
		kHelperNodes: helperNodes,
		swimSchedule: sleepTime,
		timeoutTime:  timeoutBoundaries,
		gossip:       gossip,
		logger:       logger,
		errLogger:    errLog,
	}
}

/*
*	@brief this method send a ping to the target node
*	@param IP address of the target node
*	@param listen port of the target node
 */
func (s *SWIMFailureDetector) sendPing(nodeHost string, nodeListenPort int) {
	var faultDetected bool = false

	joined := net.JoinHostPort(nodeHost, strconv.Itoa(nodeListenPort))
	conn, err := net.DialTimeout("tcp", joined, s.timeoutTime)

	// the node can't be reached (connection refused, dial timeout, ...)
	if err != nil {
		s.errLogger.ReportError(err)
		s.logger.ReportInfo(fmt.Sprintf("%s - %s is SUSPICIOUS", nodeHost, strconv.Itoa(nodeListenPort)))
		s.changeNodeState(nodeHost, strconv.Itoa(nodeListenPort), STATUS_SUSPICIOUS)
		go s.piggyBack(joined)
		s.logger.ReportInfo("Sending Help Request to K Nodes")
		return
	}

	// the write and the read of the ack must complete within the timeout
	conn.SetDeadline(time.Now().Add(s.timeoutTime))

	jsonValue, _ := s.marshaler.MarshalPing()
	conn.Write(jsonValue)

	replyData := make([]byte, 2040)

	count, err := conn.Read(replyData)
	if err != nil {
		// timeout occured
		s.changeNodeState(nodeHost, strconv.Itoa(nodeListenPort), STATUS_SUSPICIOUS)
		faultDetected = true
	} else {
		json.Unmarshal(replyData[:count], &s.swimMessageAck)
	}

	conn.Close()

	if faultDetected {
		s.gossip.SpreadMembershipListUpdates(s.manager.SetFanoutList(), NewNode(nodeHost, nodeListenPort, STATUS_SUSPICIOUS))

		s.logger.ReportInfo(fmt.Sprintf("%s - %s is SUSPICIOUS", nodeHost, strconv.Itoa(nodeListenPort)))
		go s.piggyBack(joined)
		s.logger.ReportInfo("Sending Help Request to K Nodes")
	}
}

/*
*	@brief this method implements the piggy back logics of the swim protocol
*	the parent node sends to the K helper nodes (chosed randomly) a message
*	indicating ther target node to ping.
*	@param target address and listen port
 */
func (s *SWIMFailureDetector) piggyBack(targetInfo string) {
	// the K helper nodes are chosen among the whole membership list, the target excluded
	var helperCandidates []*Node = make([]*Node, 0)

	s.nodesList.mutex.RLock()
	for _, node := range s.nodesList.clusterMetadata {
		if net.JoinHostPort(node.nodeAddress, strconv.Itoa(node.nodeListenPort)) != targetInfo {
			helperCandidates = append(helperCandidates, node)
		}
	}
	s.nodesList.mutex.RUnlock()

	if len(helperCandidates) < s.kHelperNodes {
		s.errLogger.ReportError(errors.New("Not enough K elements"))
	} else {

		var helperResponses []int = make([]int, 0)
		var eliminationCondition bool = true

		// random order of the candidates: every helper node is selected at most once
		randomOrder := rand.Perm(len(helperCandidates))

		for i := 0; i < s.kHelperNodes; i++ {
			// select the K node
			helperNode := helperCandidates[randomOrder[i]]

			piggy := s.pingPiggyBack()

			// send the piggyback message indicating the target node address and the
			// parent address
			result := piggy(helperNode.nodeAddress, helperNode.nodeListenPort, targetInfo)

			// store the result of the piggyback operation
			helperResponses = append(helperResponses, result)
		}

		host, port, _ := net.SplitHostPort(targetInfo)

		for _, result := range helperResponses {
			// if there is just only a 1 in the results
			// the target node is considered alive
			if result == 1 {
				s.changeNodeState(host, port, STATUS_ALIVE)
				eliminationCondition = false
				break
			}
		}

		// if every result are made of 0 then
		// the target node must be considered removed
		if eliminationCondition {
			s.logger.ReportInfo(fmt.Sprintf("Removing %s - %s from the Membership List", host, port))
			s.changeNodeState(host, port, STATUS_REMOVED)
			s.manager.DeleteNodeFromCluster(host, port)

			newPort, _ := strconv.Atoi(port)

			// spread the update
			go s.gossip.SpreadMembershipListUpdates(s.manager.SetFanoutList(), NewNode(host, newPort, STATUS_REMOVED))
		}
	}
}

func (s *SWIMFailureDetector) pingPiggyBack() func(string, int, string) int {
	return func(parentIP string, parentPort int, targetNode string) int {
		var piggyBackHelperNodeAck AckMessage

		castedPort := strconv.Itoa(parentPort)

		conn, err := net.DialTimeout("tcp", net.JoinHostPort(parentIP, castedPort), s.timeoutTime)
		if err != nil {
			s.errLogger.ReportError(err)
			return 0
		}
		defer conn.Close()

		// the write and the read of the ack must complete within the timeout
		conn.SetDeadline(time.Now().Add(s.timeoutTime))

		jsonValue, _ := s.marshaler.MarshalPiggyBack(net.JoinHostPort(parentIP, strconv.Itoa(parentPort)), targetNode)
		conn.Write(jsonValue)
		reply := make([]byte, 2040)

		count, err := conn.Read(reply)
		if err != nil {
			// 0 mark the target node as not reachable due to
			// the timeout of the helper node.
			return 0
		}
		json.Unmarshal(reply[:count], &piggyBackHelperNodeAck)

		return piggyBackHelperNodeAck.AckContent
	}
}

func (s *SWIMFailureDetector) changeNodeState(nodeHost, nodePort string, nodeUpdatedStatus int) {
	castedPort, _ := strconv.Atoi(nodePort)

	s.nodesList.mutex.Lock()
	defer s.nodesList.mutex.Unlock()

	// search and get the node
	for _, node := range s.nodesList.clusterMetadata {
		if node.nodeAddress == nodeHost && node.nodeListenPort == castedPort {
			node.nodeStatus = nodeUpdatedStatus
		}
	}
}

// this method represent the goroutine that has to be called
// by the server
func (s *SWIMFailureDetector) ClusterFailureDetection() {
	s.logger.ReportInfo("SWIM Protocol On")
	s.logger.ReportInfo("Failure Detection ON")
	for {
		time.Sleep(s.swimSchedule)

		// copy the nodes to ping: the list is not locked during the pings
		var nodesToPing []*Node = make([]*Node, 0)

		s.nodesList.mutex.RLock()
		for _, node := range s.nodesList.clusterMetadata {
			if node != nil {
				if node.nodeStatus != STATUS_REMOVED {
					nodesToPing = append(nodesToPing, node)
				}
			}
		}
		s.nodesList.mutex.RUnlock()

		for _, node := range nodesToPing {
			s.sendPing(node.nodeAddress, node.nodeListenPort)
		}
	}
}
