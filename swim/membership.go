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
*	This file contains the implementation of the membership protocol.
*	through which nodes can join the cluster
*
**/
package swim

import (
	"encoding/json"
	"fmt"
	"knucklesdb/wal"
	"math/rand"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type ClusterManager struct {
	// this field contains a list of nodes
	// that have joined the cluster.
	cluster        *Cluster
	seedInfo string
	syncronizer    *sync.WaitGroup
	marshaler      ProtocolMarshaer
	logger         *wal.ErrorsLogger
	gossipSpreader *Dissemination
}

type SeedNodeMetadata struct {
	SeedNodeAddress    string `yaml:"seed_address"`
	SeedNodeListenPort int    `yaml:"seed_listen_port"`
}

func NewClusterManager(syncronizer *sync.WaitGroup, cluster *Cluster, logger *wal.ErrorsLogger, gossipProtocol *Dissemination) *ClusterManager {
	return &ClusterManager{
		cluster:        cluster,
		syncronizer:    syncronizer,
		logger:         logger,
		gossipSpreader: gossipProtocol,
	}
}

/*
*	@brief Method Called by the new nodes to enter the cluster
*	@param IP address.
*	@param listen port.
**/
func (c *ClusterManager) JoinRequest(host, port string) {
	// wait for the listener
	c.syncronizer.Wait()

	var ackResult AckMessage
	c.seedInfo = c.getSeedNodeHostPort()
	// by using an infinite loop we create a stubborn link
	for {
		conn, err := net.DialTimeout("tcp", c.seedInfo, 5*time.Second)
		if err != nil {
			// the seed is not reachable: retry later
			c.logger.ReportError(err)
			time.Sleep(1 * time.Second)
			continue
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))

		data, _ := c.marshaler.MarshalJoinMessage(host, port)
		conn.Write(data)

		reply := make([]byte, 2044)

		count, err := conn.Read(reply)
		conn.Close()
		if err != nil {
			// no answer within the timeout: retry
			c.logger.ReportError(err)
			continue
		}
		json.Unmarshal(reply[:count], &ackResult)
		break
	}
}

func (c *ClusterManager) getSeedNodeHostPort() string {
	var seedNodeInfo SeedNodeMetadata
	yamlSeedNodeFile, err := os.Open("join.yaml")
	if err != nil {
		return ""
	}
	defer yamlSeedNodeFile.Close()

	fileData := make([]byte, 1000)
	count, errRead := yamlSeedNodeFile.Read(fileData)
	if errRead != nil {
		return ""
	}

	yaml.Unmarshal(fileData[:count], &seedNodeInfo)

	joined := net.JoinHostPort(seedNodeInfo.SeedNodeAddress, strconv.Itoa(seedNodeInfo.SeedNodeListenPort))
	return joined
}

/*
*	@brief this method will be called by the seed server to add new nodes to the cluster.
**/
func (c *ClusterManager) JoinCluster(address string, port int) {
	n := NewNode(address, port, STATUS_ALIVE)

	c.cluster.mutex.Lock()
	// Idempotency is achieved through the loop above
	for index, value := range c.cluster.clusterMetadata {
		if value.nodeAddress == address && value.nodeListenPort == port {
			c.cluster.clusterMetadata = slices.Delete(c.cluster.clusterMetadata, index, index+1)
			break
		}
	}
	c.cluster.clusterMetadata = append(c.cluster.clusterMetadata, n)

	// copy of the list for the goroutine below: the list can change meanwhile
	membershipList := slices.Clone(c.cluster.clusterMetadata)
	c.cluster.mutex.Unlock()

	fanoutNodeList := c.SetFanoutList()
	fmt.Println(fanoutNodeList)
	go c.gossipSpreader.SpreadMembershipList(membershipList, fanoutNodeList, true)
}

func (c *ClusterManager) CheckIfFanoutIsPossible(senderAddr string, myAddr string) bool {
	var (
		result  bool = true
		counter int  = 0
	)

	c.cluster.mutex.RLock()
	defer c.cluster.mutex.RUnlock()

	for _, replica := range c.cluster.clusterMetadata {
		castedPort := strconv.Itoa(replica.nodeListenPort)
		replicaJoinedAddr := net.JoinHostPort(replica.nodeAddress, castedPort)
		if replicaJoinedAddr == senderAddr || replicaJoinedAddr == myAddr || replicaJoinedAddr == "127.0.0.1:5050" {
			counter += 1
		}
	}

	fmt.Println(counter)

	fmt.Println(len(c.cluster.clusterMetadata))
	if counter == len(c.cluster.clusterMetadata) {
		result = false
	}

	return result
}

func (c *ClusterManager) DeleteNodeFromCluster(address, port string) {
	castedPort, _ := strconv.Atoi(port)

	c.cluster.mutex.Lock()
	defer c.cluster.mutex.Unlock()

	for index := range c.cluster.clusterMetadata {
		if c.cluster.clusterMetadata[index].nodeAddress == address && c.cluster.clusterMetadata[index].nodeListenPort == castedPort {
			c.cluster.clusterMetadata = slices.Delete(c.cluster.clusterMetadata, index, index+1)
			break
		}
	}
}

/*
*	@brief this method check if the caller is the seed node
*	@param IP address of the caller
*	@param Listen Port of the caller
*	@return result of the operation
*	@return errors occured
**/
func (c *ClusterManager) IsSeed(address string, port int) (bool, error) {
	var (
		yamlSeedNodeFile *os.File
		err              error
		seedNodeInfo     SeedNodeMetadata
	)

	yamlSeedNodeFile, err = os.Open("join.yaml")
	defer yamlSeedNodeFile.Close()

	if err != nil {
		return false, err
	}

	fileData := make([]byte, 1000)
	count, errRead := yamlSeedNodeFile.Read(fileData)
	if errRead != nil {
		return false, errRead
	}

	err = yaml.Unmarshal(fileData[:count], &seedNodeInfo)
	if err != nil {
		return false, err
	}

	// every node, the seed included, knows the address of the seed
	c.seedInfo = net.JoinHostPort(seedNodeInfo.SeedNodeAddress, strconv.Itoa(seedNodeInfo.SeedNodeListenPort))

	if seedNodeInfo.SeedNodeAddress == address && seedNodeInfo.SeedNodeListenPort == port {
		return true, nil
	}

	return false, nil
}

func (c *ClusterManager) SetFanout() (fanoutFactor int) {
	c.cluster.mutex.RLock()
	defer c.cluster.mutex.RUnlock()

	if len(c.cluster.clusterMetadata) <= 7 {
		fanoutFactor = 1
	} else {
		fanoutFactor = 3
	}

	return
}

func (c *ClusterManager) SetFanoutList() []string {
	var fanoutNodeList []string = make([]string, 0)
	var fanout int = c.SetFanout()

	c.cluster.mutex.RLock()
	defer c.cluster.mutex.RUnlock()

	// random order of the nodes: every node is selected at most once,
	// and an empty membership list gives an empty fanout list
	randomOrder := rand.Perm(len(c.cluster.clusterMetadata))

	for i := 0; i < fanout && i < len(randomOrder); i++ {
		var selectedNode = randomOrder[i]
		port := strconv.Itoa(c.cluster.clusterMetadata[selectedNode].nodeListenPort)
		fanoutNodeList = append(fanoutNodeList, net.JoinHostPort(c.cluster.clusterMetadata[selectedNode].nodeAddress, port))
	}

	return fanoutNodeList
}

func (c *ClusterManager) ClusterLen() bool {
	c.cluster.mutex.RLock()
	defer c.cluster.mutex.RUnlock()

	if len(c.cluster.clusterMetadata) > 0 {
		return true
	}
	return false
}

func (c *ClusterManager) GetClusterLen() int {
	c.cluster.mutex.RLock()
	defer c.cluster.mutex.RUnlock()

	return len(c.cluster.clusterMetadata)
} 


func (c *ClusterManager) GetSeedNodeInfos() string {
	return c.seedInfo
}
