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




package swim

import (
	"context"
	"encoding/json"
	"errors"
	"knucklesdb/wal"
	"net"
	"time"
	"strconv"
	_"sync"
	"fmt"
)

const MAX_GOSSIP_ATTEMPS int = 3
const RUNE_MEMBERSHIP_LIST_SEPARATOR rune = ','

const (
	SPREAD_MEMBERSHIP int = iota * 1
	SPREAD_UPDATES
)

type Dissemination struct {
	replicaHost, replicaPort string
	logger                    *wal.InfoLogger
	errorLogger               *wal.ErrorsLogger
	gossipGlobalContext       context.Context
	timeoutTime               time.Duration
	cluster                   *Cluster
	marshaler                 *ProtocolMarshaer
	gossipQuorum              int
	gossipQuorumSpreadingList int
}

func NewDissemination(host, port string, timeoutTime time.Duration, logger *wal.InfoLogger, errorLogger *wal.ErrorsLogger, cluster *Cluster,
	marshaler *ProtocolMarshaer) *Dissemination {
	return &Dissemination{
		replicaHost: host,
		replicaPort: port,
		logger:              logger,
		errorLogger:         errorLogger,
		gossipGlobalContext: context.Background(),
		timeoutTime:         timeoutTime,
		cluster:             cluster,
		marshaler:           marshaler,
		gossipQuorum:        0,
	}
}

func (d *Dissemination) SpreadMembershipList(membershipList []*Node, fanoutList []string, seed bool) {
	encodeClusterMetadata, err := d.marshalMembershipList(membershipList, seed)
	fmt.Println(string(encodeClusterMetadata))
	if err != nil {
		d.errorLogger.ReportError(err)
		return
	}

	for index := range fanoutList {
		d.send(fanoutList[index], encodeClusterMetadata, SPREAD_MEMBERSHIP)
	}
}

func (d *Dissemination) TransformMembershipList(cluster MembershipListMessage) []*Node {
	var (
		clusterNodes []*Node = make([]*Node, 0)
	)

	for _, node := range cluster.List {
		port, _ := strconv.Atoi(node.NodeListenPort)
		convertedNode := NewNode(node.NodeAddress, port, node.NodeStatus)
		clusterNodes = append(clusterNodes, convertedNode)
	}


	fmt.Println("List of Nodes Received!!!!")
	for _, node := range clusterNodes {
		fmt.Printf("%s - %d - %d\n", node.nodeAddress, node.nodeListenPort, node.nodeStatus)
	}

	return clusterNodes
}

func (d *Dissemination) IsMembershipListDifferent(receivedMembershipList []*Node) bool {
	var (
		different bool = false
	)

	d.cluster.mutex.RLock()
	defer d.cluster.mutex.RUnlock()

	for _, receivedReplica := range receivedMembershipList {
		castedPort := strconv.Itoa(receivedReplica.nodeListenPort)
		joined := net.JoinHostPort(receivedReplica.nodeAddress, castedPort)

		if ok := d.compareReplica(joined); !ok {
			different = true
		}
	}
	
	return different
}

// the caller must hold the cluster lock
func (d *Dissemination) compareReplica(receivedReplica string) bool {
	for _, replicaInCluster := range d.cluster.clusterMetadata {
		castedPort := strconv.Itoa(replicaInCluster.nodeListenPort)
		joined := net.JoinHostPort(replicaInCluster.nodeAddress, castedPort)

		if joined == receivedReplica {
			return true
		}
	}

	return false
}

func (d *Dissemination) IsUpdateDifferent(update *Node) bool {
	var (
		different bool = false
	)

	d.cluster.mutex.RLock()
	defer d.cluster.mutex.RUnlock()

	for _, node := range d.cluster.clusterMetadata {
		if node.nodeAddress == update.nodeAddress {
			if node.nodeListenPort == update.nodeListenPort {
				if node.nodeStatus != update.nodeStatus {
					different = true
				}
			}
		}
	}
	
	return different
}

func (d *Dissemination) MergeMembershipList(clusterMetadata []*Node) {
	d.cluster.mutex.Lock()
	defer d.cluster.mutex.Unlock()

	var differencies, length = d.getDifferencies(clusterMetadata)

	if length != 0 {
		for _, nodeToJoin := range differencies {
			d.cluster.clusterMetadata = append(d.cluster.clusterMetadata, nodeToJoin)
		}
	}

	fmt.Printf("Cluster...\n")
	for _, node := range d.cluster.clusterMetadata {
		fmt.Printf("%s - %d - %d \n", node.nodeAddress, node.nodeListenPort, node.nodeStatus)
	}
}

func (d *Dissemination) MergeUpdates(update *Node) {
	d.cluster.mutex.Lock()
	defer d.cluster.mutex.Unlock()

	for _, node := range d.cluster.clusterMetadata {
		// a node is identified by both the address and the port
		if node.nodeAddress == update.nodeAddress && node.nodeListenPort == update.nodeListenPort {
			node.nodeStatus = update.nodeStatus
		}
	}
}

// the caller must hold the cluster lock
func (d *Dissemination) getDifferencies(receivedClusterMembers []*Node) ([]*Node, int) {
	var (
		diffSlice []*Node = make([]*Node, 0)
	)

	for _, receivedReplica := range receivedClusterMembers {
		castedPort := strconv.Itoa(receivedReplica.nodeListenPort)
		joinedAddr := net.JoinHostPort(receivedReplica.nodeAddress, castedPort)

		if ok := d.compareReplica(joinedAddr); !ok {
			diffSlice = append(diffSlice, receivedReplica)
		} 
	}


	return diffSlice, len(diffSlice)
}

func (d *Dissemination) SpreadMembershipListUpdates(fanoutList []string, updateToSpread *Node) {

	for index := range fanoutList {
		encodedUpdate, _ := d.marshaler.MarshalSingleNodeUpdate(updateToSpread.nodeAddress, updateToSpread.nodeListenPort, updateToSpread.nodeStatus, net.JoinHostPort(d.replicaHost, d.replicaPort))
		d.send(fanoutList[index], encodedUpdate, SPREAD_UPDATES)
	}
}

func (d *Dissemination) send(nodeAddress string, gossipMessage []byte, operation int) {
	var (
		err error
		ack AckMessage
	)

	conn, err := net.DialTimeout("tcp", nodeAddress, d.timeoutTime)
	if err != nil {
		d.errorLogger.ReportError(err)
		return
	}
	defer conn.Close()

	// the write and the read of the ack must complete within the timeout
	conn.SetDeadline(time.Now().Add(d.timeoutTime))

	conn.Write(gossipMessage)

	data := make([]byte, 2024)

	count, err := conn.Read(data)
	if err != nil {
		d.errorLogger.ReportError(errors.New("Gossip Send Failed due to Context Timeout"))
		return
	}
	json.Unmarshal(data[:count], &ack)

	d.logger.ReportInfo("Ack Message Arrived from Neighbours")

	switch operation {
	case SPREAD_MEMBERSHIP:
		switch ack.AckContent {
		case 1, 0:
			d.gossipQuorumSpreadingList += 1
		}
	case SPREAD_UPDATES:
		switch ack.AckContent {
		case 1, 0:
			d.gossipQuorum += 1
		}
	}
}

func (d *Dissemination) marshalMembershipList(clusterData []*Node, seed bool) ([]byte, error) {
	var (
		entries = make([]MembershipEntry, 0)
		err                   error
		list []byte
		clusterMessage MembershipListMessage
	)

	if seed {
		entries = append(entries, MembershipEntry{
			NodeAddress: "127.0.0.1",
			NodeListenPort: "5050",
			NodeStatus: 0,
		})
	}


	// the nodes can be shared with the membership list
	d.cluster.mutex.RLock()
	for _, clusterNode := range clusterData {
		port := strconv.Itoa(clusterNode.nodeListenPort)
		n := MembershipEntry{NodeAddress: clusterNode.nodeAddress, NodeListenPort: port, NodeStatus: clusterNode.nodeStatus}
		entries = append(entries, n)
	}
	d.cluster.mutex.RUnlock()

	clusterMessage.MethodType = "membership"
	clusterMessage.SenderAddr = net.JoinHostPort(d.replicaHost, d.replicaPort)
	clusterMessage.List = entries

	list, err = json.Marshal(clusterMessage)

	return list, err
}
