# pgraft System Architecture

## Overview

pgraft implements a distributed consensus system using the Raft algorithm integrated with PostgreSQL. This document describes the overall system architecture, component interactions, and operational flows.

## System Components

### 1. PostgreSQL Cluster Nodes
Each PostgreSQL instance in the cluster runs the pgraft extension and participates in the Raft consensus protocol.

### 2. Raft Consensus Layer
The core consensus engine implemented in Go, providing:
- Leader election
- Log replication
- Cluster membership management
- Failure detection and recovery

### 3. Network Communication
TCP-based peer-to-peer communication between cluster nodes for:
- Raft protocol messages
- Heartbeat signals
- Log replication
- Configuration changes

### 4. Shared Memory Interface
PostgreSQL shared memory used for:
- Command queue between SQL and background worker
- Cluster state persistence
- Worker status tracking
- Command status monitoring

## High-Level Architecture

```
┌─────────────────────────────────────────────────────────────────┐
│                    PostgreSQL Cluster                          │
├─────────────────┬─────────────────┬─────────────────────────────┤
│   Node 1        │   Node 2        │   Node 3                    │
│                 │                 │                             │
│ ┌─────────────┐ │ ┌─────────────┐ │ ┌─────────────┐             │
│ │ PostgreSQL  │ │ │ PostgreSQL  │ │ │ PostgreSQL  │             │
│ │   Server    │ │ │   Server    │ │ │   Server    │             │
│ └─────────────┘ │ └─────────────┘ │ └─────────────┘             │
│         │       │         │       │         │                   │
│ ┌───────▼───────┼─────────▼───────┼─────────▼───────┐           │
│ │   pgraft      │ │   pgraft      │ │   pgraft      │           │
│ │   Extension   │ │   Extension   │ │   Extension   │           │
│ └───────┬───────┼─────────┬───────┼─────────┬───────┘           │
│         │       │         │       │         │                   │
│ ┌───────▼───────┼─────────▼───────┼─────────▼───────┐           │
│ │ Background    │ │ Background    │ │ Background    │           │
│ │   Worker      │ │   Worker      │ │   Worker      │           │
│ └───────┬───────┼─────────┬───────┼─────────┬───────┘           │
│         │       │         │       │         │                   │
│ ┌───────▼───────┼─────────▼───────┼─────────▼───────┐           │
│ │ Go Raft       │ │ Go Raft       │ │ Go Raft       │           │
│ │   Library     │ │   Library     │ │   Library     │           │
│ └───────┬───────┼─────────┬───────┼─────────┬───────┘           │
│         │       │         │       │         │                   │
└─────────┼───────┼─────────┼───────┼─────────┼───────────────────┘
          │       │         │       │         │
          └───────┼─────────┼───────┼─────────┘
                  │         │       │
          ┌───────▼─────────▼───────▼───────┐
          │        Network Layer            │
          │    (TCP Peer Communication)     │
          └─────────────────────────────────┘
```

## Component Interaction Flow

### 1. Cluster Initialization

```mermaid
sequenceDiagram
    participant U as User
    participant N1 as Node 1
    participant N2 as Node 2
    participant N3 as Node 3
    
    U->>N1: Start PostgreSQL (pgraft preloaded)
    U->>N2: Start PostgreSQL (pgraft preloaded)
    U->>N3: Start PostgreSQL (pgraft preloaded)
    N1->>N1: Worker reads initial_cluster, starts raft
    N2->>N2: Worker reads initial_cluster, starts raft
    N3->>N3: Worker reads initial_cluster, starts raft
    N1->>N2: Peer handshake (initial_cluster_token)
    N1->>N3: Peer handshake (initial_cluster_token)
    N2->>N3: Peer handshake (initial_cluster_token)
    Note over N1,N3: Election; cluster formed with 3 nodes
```

### 2. Leader Election Process

```mermaid
sequenceDiagram
    participant N1 as Node 1 (Leader)
    participant N2 as Node 2 (Follower)
    participant N3 as Node 3 (Follower)
    
    loop Heartbeat
        N1->>N2: AppendEntries (heartbeat)
        N1->>N3: AppendEntries (heartbeat)
        N2->>N1: AppendEntries Response
        N3->>N1: AppendEntries Response
    end
    
    Note over N1: Leader fails
    N2->>N2: Election timeout
    N2->>N3: RequestVote
    N3->>N2: Vote granted
    N2->>N2: Become leader
    N2->>N3: AppendEntries (heartbeat)
```

### 3. Log Replication

```mermaid
sequenceDiagram
    participant U as User
    participant L as Leader
    participant F1 as Follower 1
    participant F2 as Follower 2
    
    U->>L: INSERT/UPDATE/DELETE
    L->>L: Append to log
    L->>F1: AppendEntries (log entry)
    L->>F2: AppendEntries (log entry)
    F1->>L: AppendEntries Response
    F2->>L: AppendEntries Response
    L->>L: Commit entry
    L->>F1: AppendEntries (commit)
    L->>F2: AppendEntries (commit)
    L->>U: Transaction committed
```

## Data Flow Architecture

### 1. Command Processing Flow

```
SQL Function → Command Queue → Background Worker → Go Raft Library → Network
     ↑                                                                    ↓
     └─────────── Command Status ← Shared Memory ← Raft State ←──────────┘
```

### 2. Shared Memory Layout

```
┌─────────────────────────────────────────────────────────────┐
│                    Shared Memory                            │
├─────────────────────────────────────────────────────────────┤
│  Worker State                                               │
│  ├─ Status (IDLE/INIT/RUNNING/STOPPING/STOPPED)           │
│  ├─ Node ID, Address, Port                                 │
│  ├─ Cluster Name                                           │
│  └─ Initialization Flags                                   │
├─────────────────────────────────────────────────────────────┤
│  Command Queue (Circular Buffer)                           │
│  ├─ Command Type (INIT/ADD_NODE/REMOVE_NODE/LOG_APPEND)   │
│  ├─ Command Data                                           │
│  ├─ Timestamp                                              │
│  └─ Queue Head/Tail Pointers                               │
├─────────────────────────────────────────────────────────────┤
│  Command Status FIFO                                       │
│  ├─ Command ID                                             │
│  ├─ Status (PENDING/PROCESSING/COMPLETED/FAILED)          │
│  ├─ Error Message                                          │
│  └─ Completion Time                                        │
├─────────────────────────────────────────────────────────────┤
│  Cluster State                                             │
│  ├─ Current Leader ID                                      │
│  ├─ Current Term                                           │
│  ├─ Node Membership                                        │
│  └─ Log Statistics                                         │
└─────────────────────────────────────────────────────────────┘
```

## Network Architecture

### 1. Peer-to-Peer Communication

```
┌─────────────┐    TCP    ┌─────────────┐    TCP    ┌─────────────┐
│   Node 1    │◄─────────►│   Node 2    │◄─────────►│   Node 3    │
│             │           │             │           │             │
│ Port: 5433  │           │ Port: 5434  │           │ Port: 5435  │
│ Raft Port:  │           │ Raft Port:  │           │ Raft Port:  │
│    8001     │           │    8002     │           │    8003     │
└─────────────┘           └─────────────┘           └─────────────┘
```

### 2. Message Types

- **RequestVote**: Candidate requesting votes during elections
- **AppendEntries**: Leader sending log entries and heartbeats
- **InstallSnapshot**: Leader sending snapshot to catch up slow followers
- **Heartbeat**: Regular leader-to-follower communication

## Failure Scenarios and Recovery

### 1. Leader Failure

```
Normal Operation → Leader Fails → Election Timeout → New Election → New Leader
```

### 2. Network Partition

```
Full Connectivity → Network Split → Partition A (majority) → Partition B (minority)
                                          ↓                        ↓
                                   Continues Operation      Stops Accepting Writes
```

### 3. Node Recovery

```
Node Down → Node Restarts → Joins Cluster → Catches Up Log → Active Participant
```

## Security Considerations

### 1. Network Security
- TCP connections between peers
- Configurable IP addresses and ports
- Optional TLS between peers
- Optional client port over HTTP or HTTPS, off by default, with
  certificates or passwords for authentication

### 2. Access Control
- PostgreSQL's native authentication
- Extension functions require appropriate privileges
- Shared memory access controlled by PostgreSQL

## Performance Characteristics

### 1. Latency
- Leader election: a follower calls one between one and two election timeouts
  (`pgraft.election_timeout`) after it last heard from the leader
- Log replication: a write waits until a majority has it on disk, so for the
  network and the disks
- [Benchmarks](../operations/benchmarks.md) describes how to measure both

### 2. Throughput
- Single leader handles all writes
- Writes over SQL are carried out one after the other; those over the client
  port that are under way at the same time can share a sync of the raft log
- Followers can serve read-only queries
- Every member gets every write, so more members do not make writes faster

### 3. Scalability
- Optimal with 3-5 nodes
- More nodes increase election time
- Network partitions affect availability

## Configuration Parameters

### 1. Membership and Network Settings
- `pgraft.name`: This member's name
- `pgraft.initial_cluster`: All members as `name=http://host:port`; a member's raft ID is taken from its name
- `pgraft.listen_peer_urls`: Host and port the raft peer listener binds to
- `pgraft.initial_cluster_token`: Shared token that peers use to authenticate each other

### 2. Raft Parameters
- `pgraft.heartbeat_interval`: Heartbeat frequency (ms, a multiple of the tick)
- `pgraft.election_timeout`: Election timeout (ms, a multiple of the tick)
- `pgraft.tick_interval`: Length of a raft tick (ms)
- `pgraft.snapshot_count`: Applied entries between snapshots

### 3. Storage
- `pgraft.data_dir`: Directory for this node's raft state

See the [Configuration](../user-guide/configuration.md) reference for
every parameter.

## Monitoring and Observability

### 1. Cluster Health
- Leader election status
- Node membership status
- Network connectivity
- Log replication lag

### 2. Performance Metrics
- Command processing latency
- Network message rates
- Memory usage
- Background worker status

### 3. Logging
- Raft protocol events
- Network communication
- Error conditions
- Performance statistics

## Deployment Considerations

### 1. Hardware Requirements
- Sufficient RAM for shared memory
- Network bandwidth for replication
- Disk I/O for log persistence
- CPU for consensus processing

### 2. Network Requirements
- Low-latency network between nodes
- Reliable network connectivity
- Sufficient bandwidth for replication
- Firewall configuration for peer ports

### 3. PostgreSQL Configuration
- Shared memory allocation
- Background worker limits
- Connection limits
- Logging configuration

This architecture provides a robust foundation for distributed PostgreSQL clusters with automatic failover, consistent replication, and high availability.