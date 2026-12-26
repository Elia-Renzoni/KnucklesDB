/*	Copyright 2026 Elia Renzoni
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

package store

import (
	"knucklesdb/wal"
	"sync"
	"time"
)

type Supervisor struct {
	mu              sync.RWMutex
	workers         map[int]*SingularUpdateQueue
	maxWorkers      int
	savingCh        chan *Victim
	wakeUpCh        chan struct{}
	savedRequests   []*Victim
	savedReqTimeout time.Duration
	bPool           *BufferPool
	logger          *wal.InfoLogger
}

func NewSupervisor(bPool *BufferPool, logger *wal.InfoLogger) *Supervisor {
	s := &Supervisor{
		maxWorkers:      250,
		workers:         make(map[int]*SingularUpdateQueue),
		savingCh:        make(chan *Victim, 250),
		savedRequests:   make([]*Victim, 0),
		wakeUpCh:        make(chan struct{}, 1),
		savedReqTimeout: 20 * time.Second,
		bPool:           bPool,
		logger:          logger,
	}

	s.workers[0] = NewSingularUpdateQueue(
		NewDetectorBuffer(
			bPool,
			logger,
		),
		3*time.Second,
	)
	go s.workers[0].UpdateQueueReader()
	go s.PingWorkers()
	return s
}

func (s *Supervisor) Forward(v *Victim) {
	var ttlKey = v.ttl

	s.mu.Lock()
	defer s.mu.Unlock()

	queue, ok := s.workers[ttlKey]
	if ok {
		queue.AddVictimPage(v)
		return
	}

	if len(s.workers) < s.maxWorkers {
		queue = NewSingularUpdateQueue(
			NewDetectorBuffer(
				s.bPool,
				s.logger,
			),
			time.Duration(ttlKey)*time.Second,
		)
		s.workers[ttlKey] = queue
		go queue.UpdateQueueReader()
		queue.AddVictimPage(v)
		return
	}

	s.SaveRequestUntil(v)
}

func (s *Supervisor) PingWorkers() {
	ticker := time.NewTicker(30 * time.Second)

	for range ticker.C {
		s.mu.Lock()
		for ttlKey, worker := range s.workers {
			if ttlKey == 0 {
				continue
			}

			// a key lives up to 2*ttl after the last write: wait for 3*ttl so
			// that the worker has evicted all its keys before being stopped
			idleLimit := max(time.Minute, 3*worker.clockSweepDuration)

			if time.Since(worker.idleTime) >= idleLimit {
				delete(s.workers, ttlKey)
				worker.DestroyQueueReader()

				select {
				case s.wakeUpCh <- struct{}{}:
				default:
				}
			}
		}
		s.mu.Unlock()
	}
}

func (s *Supervisor) SaveRequestUntil(v *Victim) {
	for {
		select {
		case v := <-s.savingCh:
			s.savedRequests = append(s.savedRequests, v)
		case <-s.wakeUpCh:
			if len(s.savedRequests) > 0 {
				victim := s.savedRequests[0]
				s.Forward(victim)
				copy(s.savedRequests, s.savedRequests[1:])
				s.savedRequests = s.savedRequests[:len(s.savedRequests)-1]
			}
		case <-time.After(s.savedReqTimeout):
			clear(s.savedRequests)
		}
	}
}
