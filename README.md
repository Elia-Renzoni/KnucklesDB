# KnucklesDB
Key Value Store as a Failure Detector

KnucklesDB is a key-value store that serves as a failure detector for distributed environments, such as microservice architectures, horizontal scaling, and unstructured peer-to-peer systems, like cluster-based distributed systems. <br>

Through the paginator algorithm, it is possible for a single replica to manage nearly 3,000 nodes. The failure detector model is based on the Clock Pagination Algorithm.

## Key Features
* KnucklesDB is an eventually consistent database.
* KnucklesDB is based on a leaderless architecture.
* KnucklesDB uses version vectors to resolve write-write conflicts and provide anti-entropy.
* KnucklesDB uses a WAL and does not store any items on disk.
* KnucklesDB's crash recovery model is not based on full checkpointing, but rather on reading the WAL.
* KnucklesDB cluster membership is based on the SWIM protocol.
* KnucklesDB supports a custom TTL for each key.

## Eventual Consistency
KnucklesDB is a distributed, eventually consistent database, meaning it supports the weakest data consistency model. It can therefore be considered a distributed AP system that, in the event of a network partition, allows update operations on the database state at the cost of returning stale reads. Eventual consistency is achieved through the use of the gossip protocol, which is naturally eventually consistent; additionally, KnucklesDB also utilizes version vectors to handle write-write conflicts.

## Leaderless Architecture
KnucklesDB was designed and implemented with a leaderless architecture, meaning it consists of so-called flat groups—process groups in which replicas do not have well-defined roles relative to one another. Leader-based architectures are essential for ensuring a stronger data consistency model, such as Linearizability, Serializability, or even Sequential Consistency. However, since KnucklesDB is an eventually consistent database, using a primary-backup architecture would not have made sense. Such an approach would have also introduced additional overhead due to the need for distributed consensus protocols that assume fail-noisy conditions regarding the leader.

Thanks to its architecture, KnucklesDB can be scaled horizontally with great ease and simplicity. This is particularly useful in unstructured P2P networks, where database failures could result in the loss of the entire network.

## Clock Algorithm
KnucklesDB uses a paging algorithm that is an implementation of the clock algorithm with a second chance. By default, this algorithm is scheduled every three seconds; a key can also choose its own interval (see [Custom TTL](#custom-ttl)). In the first phase, it sets the flag related to each entry in memory to false. In the second phase, it checks the flags one last time—entries with a false flag will be removed from memory.

This algorithm is particularly useful because it allows clients to set a heartbeat time that can be relatively high, such as four seconds.

## Custom TTL
Each key can choose how often the clock algorithm checks it. The interval, in seconds, is written in the key itself, between a `*` and a `/`. The name can go after the TTL, before it, or on both sides:
```
*<seconds>/<name>
<name>*<seconds>/
<name>*<seconds>/<name>
```

A key is evicted at the second check after its last write, so a TTL of `N` is written as `N+N`: the key is removed between `N` and `2N` seconds after the last write.

| Key | TTL | Evicted after the last write |
|---|---|---|
| `orders` | 3+3 (default) | 3–6 seconds |
| `*7/orders` | 7+7 | 7–14 seconds |
| `orders*1/` | 1+1 | 1–2 seconds |
| `orders*4/eu` | 4+4 | 4–8 seconds |

* `<seconds>` must be an integer from 1 to 86400 (one day). Keys without a TTL, or with an invalid one (zero, negative, too large or not a number), use the default.
* The TTL is part of the key: read it with the same full key used to write it. `*7/orders`, `orders*7/` and `orders` are three different keys.

A supervisor manages the TTLs. Each distinct TTL has its own worker, a goroutine that runs the clock algorithm at that interval, and keys with the same TTL share the same worker. Workers are created when a TTL is used for the first time, up to 250 including the default one. A worker that receives no writes for 60 seconds, or for three times its interval if longer, is stopped; it is created again when needed. The default worker is never stopped.

## WAL
KnucklesDB uses a Write-Ahead Log (WAL) to achieve durability. Specifically, the WAL plays a vital role in reconstructing memory contents after a crash. The logger was designed with the assumption that set operations occur repeatedly at a predefined frequency of less than six seconds.

This greatly simplified the implementation of the logger since, by using an offset storage system associated with hash keys, it was possible to eliminate the issue of the file potentially growing indefinitely. The module that implements the WAL stores hash keys and their corresponding offsets in a hash map. This way, write operations approach O(1) after the initial O(n) storage of data in the file.

The WAL was implemented without global mutexes, as they can create bottlenecks and introduce latency in request execution. Instead, a mutual exclusion mechanism is implemented using the Singular Update Queue pattern.
The recovery phase does not rely on distributed snapshots aimed at recovering a global view of the state. This is because KnucklesDB is an eventually consistent database, and it is therefore legitimate for the state to present inconsistencies upon reboot. This design choice simplifies the recovery phase, making it faster.

## How To Run
The `Makefile` builds a container image (`Containerfile`) and runs one node with `podman`, or a whole cluster with `podman-compose` (`podman-compose.yml`). Each node runs in its own container, `knuckles-<port>`, and keeps its WAL in its own volume, `knuckles-wal-<port>`, so the WAL survives a restart. The seed node is `127.0.0.1:5050`.

You need Linux with `podman` and `podman-compose`. The containers use the host network, because the seed address `127.0.0.1:5050` is fixed in the gossip: all the nodes must share the same loopback, each with its own port.

### Single Node
In the first terminal, start the seed node in the foreground (Ctrl+C to stop it):
```
make run
```

In a second terminal, write and read a key:
```
make set KEY=foo VALUE=bar     # {"ack":"1"}
make get KEY=foo               # {"ack":"bar"}
make get KEY=nope              # {"ack":"Cache Miss"}
```

A key that is not written again is evicted by the clock algorithm after about 3–6 seconds. To keep it alive, write it repeatedly with `make set-loop`, as the client does:
```
make set-loop KEY=foo VALUE=bar    # writes the key every second, Ctrl+C to stop
```

To use a [custom TTL](#custom-ttl), put it in the key. Quote the key, because `*` is a special character in the shell:
```
make set KEY='foo*4/' VALUE=bar    # evicted after about 4–8 seconds
make get KEY='foo*4/'
```

### Cluster
Start 3 nodes in the background (`127.0.0.1:5050` is the seed, then `5051` and `5052`):
```
make cluster
```

Write to the seed repeatedly, and read the key from every node to see the replication:
```
make set-loop KEY=svc VALUE=10.0.0.1 EVERY=0.2
make get-all KEY=svc
# 127.0.0.1:5050 -> {"ack":"10.0.0.1"}
# 127.0.0.1:5051 -> {"ack":"10.0.0.1"}
# 127.0.0.1:5052 -> {"ack":"10.0.0.1"}
```

The replicas receive the key through the gossip, which starts once the seed has collected at least 5 writes and sends each batch to a random replica. A replica can therefore answer `Cache Miss` for a few seconds. A single `make set` is not enough to reach the replicas: use `make set-loop`.

Monitor the nodes, follow the log of one of them, then stop the cluster:
```
make status             # which nodes are up
make monitor            # live resource usage, Ctrl+C to stop
make logs NODE=5051    # Ctrl+C to stop following
make stop
```

### Commands
| Command | Description |
|---|---|
| `make image` | Builds the container image. `run` and `cluster` do it automatically. |
| `make build` | Builds the server binary into `bin/knuckles`, without containers. |
| `make run [PORT=5050]` | Runs one node in a container, in the foreground. With a port other than 5050, the node joins the seed. |
| `make cluster [NODES=3]` | Runs `NODES` containers in the background, from port 5050. Up to 5: to have more, add services to `podman-compose.yml`. |
| `make stop` | Stops and removes the containers started by `make cluster`. The WAL volumes are kept. |
| `make logs [NODE=5050]` | Follows the log of the node. |
| `make status` | Shows the state of every node, including the ones that crashed. |
| `make monitor [EVERY=1]` | Shows live CPU, memory, disk and process usage of the running nodes, until Ctrl+C. |
| `make set KEY=k VALUE=v [NODE=5050]` | Writes the key once on the node. |
| `make set-loop KEY=k VALUE=v [NODE=5050] [EVERY=1]` | Writes the key every `EVERY` seconds, as the client does, until Ctrl+C. |
| `make get KEY=k [NODE=5050]` | Reads the key from the node. |
| `make get-all KEY=k [NODES=3]` | Reads the key from every node of the cluster. It only reads: it does not trigger the replication. |
| `make clean` | Stops the cluster and deletes `bin/`, the container image and the WAL volumes. |

`set`, `set-loop` and `get` use `curl` in `telnet://` mode, which sends the JSON message over a plain TCP connection. Keys and values are sent in base64, because the server reads them as `[]byte`.

### Without make
From the `server` folder, which contains `join.yaml`:
```
go build -o knuckles .
./knuckles -h 127.0.0.1 -p 5050
```
Use `-h 127.0.0.1` rather than the default `localhost`: the node recognises itself as the seed only if its address matches `seed_address` in `join.yaml`.

## Testing
```
make test-short    # unit tests (version vectors, gossip, SWIM)
make test          # unit tests and the end-to-end tests
make e2e           # only the end-to-end tests, with output
make test-race     # all the tests with the race detector
```

The end-to-end tests (`e2e/`) start a real cluster of 3 nodes inside the test process and check the membership, the replication, the convergence of the versions, the LLW and the failure detection. They take about 25 seconds and need the ports 5050–5052 to be free.