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

package vvector_test

import (
	"bytes"
	"encoding/json"
	"knucklesdb/vvector"
	"testing"
)

// The order between the received version and the memorized one decides
// what the replica does during the LLW: only HAPPENS_AFTER overwrites the memory.
func TestCompareAndUpdateVersions(t *testing.T) {
	tests := []struct {
		name      string
		received  int
		memorized int
		want      int
	}{
		{"received version is newer", 3, 2, vvector.HAPPENS_AFTER},
		{"received version is older", 1, 2, vvector.HAPPENS_BEFORE},
		{"same version", 2, 2, vvector.HAPPENS_CONCURRENT},
		{"first version against an empty memory", 1, 0, vvector.HAPPENS_AFTER},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			versioning := vvector.NewDataVersioning()
			received := vvector.VersionVectorMessage{Key: []byte("key"), Value: []byte("value"), Version: tt.received}

			versioning.CompareAndUpdateVersions(received, tt.memorized)

			if versioning.Order != tt.want {
				t.Errorf("received %d, memorized %d: got order %d, want %d", tt.received, tt.memorized, versioning.Order, tt.want)
			}
		})
	}
}

func TestNewDataVersioningHasNoOrder(t *testing.T) {
	if order := vvector.NewDataVersioning().Order; order != -1 {
		t.Errorf("got order %d, want -1", order)
	}
}

// The order is recomputed on every comparison: the result of the previous one is never kept.
func TestCompareAndUpdateVersionsOverwritesThePreviousOrder(t *testing.T) {
	versioning := vvector.NewDataVersioning()

	versioning.CompareAndUpdateVersions(vvector.VersionVectorMessage{Version: 5}, 1)
	versioning.CompareAndUpdateVersions(vvector.VersionVectorMessage{Version: 1}, 5)

	if versioning.Order != vvector.HAPPENS_BEFORE {
		t.Errorf("got order %d, want HAPPENS_BEFORE (%d)", versioning.Order, vvector.HAPPENS_BEFORE)
	}
}

// The gossip messages carry the entries as JSON: key, value and version must survive the round trip.
func TestMarshalVersionVectorMessage(t *testing.T) {
	encoded, err := vvector.NewVersionVectorMarshaler().MarshalVersionVectorMessage([]byte("svc"), []byte("10.0.0.1"), 7)
	if err != nil {
		t.Fatal(err)
	}

	var decoded vvector.VersionVectorMessage
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(decoded.Key, []byte("svc")) || !bytes.Equal(decoded.Value, []byte("10.0.0.1")) || decoded.Version != 7 {
		t.Errorf("got (%s, %s, %d), want (svc, 10.0.0.1, 7)", decoded.Key, decoded.Value, decoded.Version)
	}
}
