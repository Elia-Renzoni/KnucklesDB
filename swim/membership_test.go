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


package swim_test

import (
	"testing"
	"sync"
	"knucklesdb/swim"
	"knucklesdb/wal"
)

func TestIsSeed(t *testing.T) {
	clusterManager := swim.NewClusterManager(&sync.WaitGroup{}, swim.NewCluster(), wal.NewErrorsLogger(), nil)

	result, err := clusterManager.IsSeed("127.0.0.1", 5050)
	if err != nil {
		t.Log(err)
	}

	if result == false {
		t.Fail()
	}
}