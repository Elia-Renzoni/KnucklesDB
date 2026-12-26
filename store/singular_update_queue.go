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
* This file contains the implementation of the Singular Update Queue pattern,
*  according to which no locks are used to protect shared resources.
*  Instead, there is a single goroutine that reads from a channel and updates the information in the shared area itself.
*
*  channel [][][][][][][][][] <- reader -> buffer
 */

package store

import (
	"time"
)

type SingularUpdateQueue struct {
	updateQueue        chan *Victim
	stopCh             chan struct{}
	detectorBuffer     *DetectorBuffer
	idleTime           time.Time
	clockSweepDuration time.Duration
}

func NewSingularUpdateQueue(clockBuffer *DetectorBuffer, clockSweepDuration time.Duration) *SingularUpdateQueue {
	return &SingularUpdateQueue{
		updateQueue:        make(chan *Victim),
		stopCh:             make(chan struct{}),
		detectorBuffer:     clockBuffer,
		clockSweepDuration: clockSweepDuration,
	}
}

/**
*  @brief This method must be called by the store to update the buffer with the new entries.
*  @param page to add
*
 */
func (s *SingularUpdateQueue) AddVictimPage(page *Victim) {
	s.idleTime = time.Now()
	s.updateQueue <- page
}

func (s *SingularUpdateQueue) DestroyQueueReader() {
	s.stopCh <- struct{}{}
}

/**
*
* @brief This method implements the core of the goroutine that will read data from the buffer
*  and update the shared resource. Every three seconds the same goroutine runs a round
*  of the clock algorithm, so the buffer is never accessed concurrently.
*
 */
func (s *SingularUpdateQueue) UpdateQueueReader() {
	s.detectorBuffer.logger.ReportInfo("Clock Algorithm ON")
	ticker := time.NewTicker(s.clockSweepDuration)

	for {
		select {
		case victim := <-s.updateQueue:
			ok := s.detectorBuffer.SearchPage(victim)
			if ok {
				s.detectorBuffer.UpdateVictimEpoch(victim)
			} else {
				s.detectorBuffer.AddToDetectorBuffer(victim)
			}
		case <-ticker.C:
			s.detectorBuffer.ClockPageEviction()
		case <-s.stopCh:
			return
		}
	}
}
