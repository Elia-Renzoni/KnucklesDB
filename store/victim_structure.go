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
*	This file contains the structure of a cache page stored in the buffer queue
*	for the clock algorithm
*
**/

package store

type Victim struct {
	epoch  bool
	key    []byte
	pageID int
	ttl    int
}

func NewVictim(key []byte, pid int, ttl int) *Victim {
	return &Victim{
		epoch:  true,
		key:    key,
		pageID: pid,
		ttl:    ttl,
	}
}
