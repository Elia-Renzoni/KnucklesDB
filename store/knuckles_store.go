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
*	This file contains the interface through which the server will access the data
*   The API is straightforward, as is based of only two methods: Get and Set.
*
**/
package store

import (
	"bytes"
	"knucklesdb/consensus"
	"strconv"
)

type KnucklesMap struct {
	// current size of the main data structure
	size uint32

	// pointer to the buffer pool
	bufferPool *BufferPool

	// pointer to the binder class
	addressTranslator *AddressBinder

	// pointer to the hash function implementation
	hasher *SpookyHash

	supervisor *Supervisor

	walAPI *Recover

	bufferToInfect *consensus.InfectionBuffer
}

func NewKnucklesMap(bPool *BufferPool, t *AddressBinder, h *SpookyHash, supervisor *Supervisor, walAPI *Recover,
	buffer *consensus.InfectionBuffer) *KnucklesMap {
	return &KnucklesMap{
		size:              0,
		bufferPool:        bPool,
		addressTranslator: t,
		hasher:            h,
		supervisor:        supervisor,
		walAPI:            walAPI,
		bufferToInfect:    buffer,
	}
}

/**
*	@brief Add a new key-value pair to a bucket
*	@param key
*   @param value
**/
func (k *KnucklesMap) Set(key []byte, value []byte, version int, infectionFlag bool) {
	var (
		hash   uint32
		pageID uint32
	)

	ttl := findTTL(key)

	hash = k.hasher.Hash32(key)
	pageID = k.addressTranslator.TranslateHash(hash)
	k.bufferPool.WritePage(int(pageID), key, value, version)
	k.supervisor.Forward(NewVictim(key, int(pageID), ttl))

	// write the operation to the WAL to reach strong durability.
	k.walAPI.SetOperationWAL(hash, key, value)

	_, _, currentVersion := k.Get(key)

	// if the write is sent by a client set the entry into the
	// infection buffer.
	if infectionFlag {
		k.bufferToInfect.WriteInfection(consensus.NewEntry(key, value, currentVersion))
	}
}

/**
*	@brief Search a value using the given key
*	@param search key
*	@return value stored in a bucket
 */
func (k *KnucklesMap) Get(key []byte) (error, []byte, int) {
	var (
		hash   uint32
		pageID uint32
	)

	hash = k.hasher.Hash32(key)
	pageID = k.addressTranslator.TranslateHash(hash)
	err, value, version := k.bufferPool.ReadPage(int(pageID), key)
	return err, value, version
}

// maxTTL is the highest custom TTL, in seconds (one day). It also keeps the
// conversion to time.Duration from overflowing.
const maxTTL = 86400

// findTTL reads the TTL from a key like name*seconds/rest. It returns 0, the
// default TTL, when the value is missing or not valid.
func findTTL(key []byte) int {
	_, rest, ok := bytes.Cut(key, []byte("*"))
	if !ok {
		return 0
	}

	val, _, ok := bytes.Cut(rest, []byte("/"))
	if !ok {
		return 0
	}

	ttl, _ := strconv.Atoi(string(val))
	if ttl < 0 || ttl > maxTTL {
		return 0
	}

	return ttl
}
