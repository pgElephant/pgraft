
# pgraft Tutorial: Complete Setup and Usage Guide

This tutorial will walk you through setting up a complete **pgraft** cluster from scratch, including installation, configuration, and advanced usage scenarios.

## Table of Contents

1. [Prerequisites](#prerequisites)
2. [Installation](#installation)
3. [Basic Cluster Setup](#basic-cluster-setup)
4. [Advanced Configuration](#advanced-configuration)
5. [Cluster Operations](#cluster-operations)
6. [Monitoring and Maintenance](#monitoring-and-maintenance)
7. [Troubleshooting](#troubleshooting)
8. [Best Practices](#best-practices)

## Prerequisites

### System Requirements

- **Operating System**: Linux or macOS
- **PostgreSQL**: Version 14 to 18
- **Go**: Version 1.23 or higher
- **Memory**: Minimum 2GB RAM per node
- **Disk**: Minimum 10GB free space per node
- **Network**: Reliable network connectivity between nodes

### Software Dependencies

See [Installation](../getting-started/installation.md) for the packages
each platform needs (including json-c and pkg-config).

## Installation

### Step 1: Download and Build

```bash
# Clone the repository
git clone https://github.com/pgelephant/pgraft.git
cd pgraft

# Build and install the extension
make clean
make PG_CONFIG=/usr/local/pgsql.17/bin/pg_config
sudo make install PG_CONFIG=/usr/local/pgsql.17/bin/pg_config
```

### Step 2: Verify Installation

```bash
# Check if extension files are installed
ls -la $(/usr/local/pgsql.17/bin/pg_config --pkglibdir)/pgraft*
ls -la $(/usr/local/pgsql.17/bin/pg_config --sharedir)/extension/pgraft*

# Expected output:
# pgraft.so and pgraft_go.so (.dylib on macOS)
# pgraft.control
# pgraft--2.0.0.sql, pgraft--1.0--2.0.0.sql
```

## Basic Cluster Setup

### Step 1: Prepare PostgreSQL Instances

Create three PostgreSQL instances for our cluster:

```bash
# Create data directories
mkdir -p /data/node1 /data/node2 /data/node3

# Initialize databases
/usr/local/pgsql.17/bin/initdb -D /data/node1
/usr/local/pgsql.17/bin/initdb -D /data/node2
/usr/local/pgsql.17/bin/initdb -D /data/node3

# Raft state directories, one per node, outside the data directories
mkdir -p /data/raft1 /data/raft2 /data/raft3
chmod 700 /data/raft1 /data/raft2 /data/raft3
```

Each node gets its own PostgreSQL port (5433 to 5435) and its own raft
peer port (7001 to 7003). The peer port carries raft traffic between
the nodes and is the one that appears in `pgraft.initial_cluster`.

### Step 2: Configure PostgreSQL

**Node 1 Configuration (`/data/node1/postgresql.conf`):**

```ini
# Network settings
listen_addresses = '*'
port = 5433

# Load pgraft extension
shared_preload_libraries = 'pgraft'

# pgraft configuration
pgraft.name = 'node1'
pgraft.initial_cluster = 'node1=http://127.0.0.1:7001,node2=http://127.0.0.1:7002,node3=http://127.0.0.1:7003'
pgraft.listen_peer_urls = 'http://127.0.0.1:7001'
pgraft.initial_advertise_peer_urls = 'http://127.0.0.1:7001'
pgraft.listen_client_urls = 'http://127.0.0.1:2371'
pgraft.advertise_client_urls = 'http://127.0.0.1:2371'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'tutorial-cluster'
pgraft.data_dir = '/data/raft1'

# Logging for debugging
log_min_messages = info
log_line_prefix = '%t [%p]: [%l-1] user=%u,db=%d,app=%a,client=%h '
log_checkpoints = on
log_connections = on
log_disconnections = on
log_lock_waits = on
```

**Node 2 Configuration (`/data/node2/postgresql.conf`):**

```ini
# Network settings
listen_addresses = '*'
port = 5434

# Load pgraft extension
shared_preload_libraries = 'pgraft'

# pgraft configuration
pgraft.name = 'node2'
pgraft.initial_cluster = 'node1=http://127.0.0.1:7001,node2=http://127.0.0.1:7002,node3=http://127.0.0.1:7003'
pgraft.listen_peer_urls = 'http://127.0.0.1:7002'
pgraft.initial_advertise_peer_urls = 'http://127.0.0.1:7002'
pgraft.listen_client_urls = 'http://127.0.0.1:2372'
pgraft.advertise_client_urls = 'http://127.0.0.1:2372'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'tutorial-cluster'
pgraft.data_dir = '/data/raft2'

# Logging for debugging
log_min_messages = info
log_line_prefix = '%t [%p]: [%l-1] user=%u,db=%d,app=%a,client=%h '
log_checkpoints = on
log_connections = on
log_disconnections = on
log_lock_waits = on
```

**Node 3 Configuration (`/data/node3/postgresql.conf`):**

```ini
# Network settings
listen_addresses = '*'
port = 5435

# Load pgraft extension
shared_preload_libraries = 'pgraft'

# pgraft configuration
pgraft.name = 'node3'
pgraft.initial_cluster = 'node1=http://127.0.0.1:7001,node2=http://127.0.0.1:7002,node3=http://127.0.0.1:7003'
pgraft.listen_peer_urls = 'http://127.0.0.1:7003'
pgraft.initial_advertise_peer_urls = 'http://127.0.0.1:7003'
pgraft.listen_client_urls = 'http://127.0.0.1:2373'
pgraft.advertise_client_urls = 'http://127.0.0.1:2373'
pgraft.initial_cluster_state = 'new'
pgraft.initial_cluster_token = 'tutorial-cluster'
pgraft.data_dir = '/data/raft3'

# Logging for debugging
log_min_messages = info
log_line_prefix = '%t [%p]: [%l-1] user=%u,db=%d,app=%a,client=%h '
log_checkpoints = on
log_connections = on
log_disconnections = on
log_lock_waits = on
```

### Step 3: Start PostgreSQL Instances

```bash
# Start all three nodes
/usr/local/pgsql.17/bin/pg_ctl -D /data/node1 -l /data/node1/logfile start
/usr/local/pgsql.17/bin/pg_ctl -D /data/node2 -l /data/node2/logfile start
/usr/local/pgsql.17/bin/pg_ctl -D /data/node3 -l /data/node3/logfile start

# Verify they're running
ps aux | grep postgres
```

### Step 4: Create the Extension

The cluster forms on its own as soon as the servers start: each node's
pgraft background worker reads `pgraft.initial_cluster` and the nodes
elect a leader. There is no SQL step to initialize raft or to add the
initial members.

To use the SQL functions, create the extension on each node:

```bash
psql -h 127.0.0.1 -p 5433 -U postgres -c "CREATE EXTENSION IF NOT EXISTS pgraft;"
psql -h 127.0.0.1 -p 5434 -U postgres -c "CREATE EXTENSION IF NOT EXISTS pgraft;"
psql -h 127.0.0.1 -p 5435 -U postgres -c "CREATE EXTENSION IF NOT EXISTS pgraft;"
```

### Step 5: Verify Cluster Formation

```bash
psql -h 127.0.0.1 -p 5433 -U postgres
```

```sql
-- All three members, as this node sees them
SELECT * FROM pgraft.get_nodes();
SELECT * FROM pgraft.get_cluster_status();
SELECT pgraft.get_worker_state();
```

### Step 6: Verify Cluster Health

Check each node to ensure they're properly connected:

```bash
# Check Node 1
psql -h 127.0.0.1 -p 5433 -U postgres -c "SELECT pgraft.is_leader(), pgraft.get_term(), pgraft.get_leader();"

# Check Node 2
psql -h 127.0.0.1 -p 5434 -U postgres -c "SELECT pgraft.is_leader(), pgraft.get_term(), pgraft.get_leader();"

# Check Node 3
psql -h 127.0.0.1 -p 5435 -U postgres -c "SELECT pgraft.is_leader(), pgraft.get_term(), pgraft.get_leader();"
```

Expected output should show:
- One node as leader (`pgraft.is_leader()` returns `true`)
- Same term number on all nodes
- Same leader ID on all nodes

## Advanced Configuration

### Raft Timing

`pgraft.election_timeout` and `pgraft.heartbeat_interval` control how
quickly a failed leader is replaced. Raft counts time in 100 ms ticks,
so use multiples of 100, and keep the election timeout about ten times
the heartbeat interval. Both are read only when the server starts.

**Low-latency network (the defaults):**

```ini
pgraft.heartbeat_interval = 100
pgraft.election_timeout = 1000
```

**Higher-latency network:**

```ini
pgraft.heartbeat_interval = 300
pgraft.election_timeout = 3000
```

### Security Configuration

pgraft does not implement TLS: raft traffic between nodes is
unencrypted, and the `pgraft.*` TLS settings are accepted but ignored.
PostgreSQL's own `ssl` settings protect client connections only, not
raft traffic. Peers authenticate each other with
`pgraft.initial_cluster_token`, so choose a token that is hard to guess
and keep it the same on every node.

Allow the raft peer ports only from the cluster's own nodes. On a real
deployment, with each node on its own host, that looks like:

```bash
# Example for iptables: accept raft traffic from the other nodes only
sudo iptables -A INPUT -p tcp --dport 7001 -s 10.0.0.1 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 7001 -s 10.0.0.2 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 7001 -s 10.0.0.3 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 7001 -j DROP
```

## Cluster Operations

### Adding a New Node

A node added to a running cluster starts with
`pgraft.initial_cluster_state = 'existing'` and is added with
`pgraft.add_node()` on the leader.

1. **Prepare the new node:**
```bash
mkdir -p /data/node4 /data/raft4
chmod 700 /data/raft4
/usr/local/pgsql.17/bin/initdb -D /data/node4
```

Configure `/data/node4/postgresql.conf` like the other nodes, with
`port = 5436` and:

```ini
pgraft.name = 'node4'
pgraft.initial_cluster = 'node1=http://127.0.0.1:7001,node2=http://127.0.0.1:7002,node3=http://127.0.0.1:7003,node4=http://127.0.0.1:7004'
pgraft.listen_peer_urls = 'http://127.0.0.1:7004'
pgraft.initial_advertise_peer_urls = 'http://127.0.0.1:7004'
pgraft.listen_client_urls = 'http://127.0.0.1:2374'
pgraft.advertise_client_urls = 'http://127.0.0.1:2374'
pgraft.initial_cluster_state = 'existing'
pgraft.initial_cluster_token = 'tutorial-cluster'
pgraft.data_dir = '/data/raft4'
```

The new member is appended to the end of `pgraft.initial_cluster`, so
its raft ID is 4 and the existing members keep theirs.

2. **Add it on the leader**, giving its raft ID, host and raft peer port
(7004, not the PostgreSQL port 5436):
```sql
-- Connect to the leader (check with SELECT pgraft.is_leader();)
SELECT pgraft.add_node(4, '127.0.0.1', 7004);
```

3. **Start the new node and create the extension:**
```bash
/usr/local/pgsql.17/bin/pg_ctl -D /data/node4 -l /data/node4/logfile start
psql -h 127.0.0.1 -p 5436 -U postgres -c "CREATE EXTENSION IF NOT EXISTS pgraft;"
psql -h 127.0.0.1 -p 5436 -U postgres -c "SELECT * FROM pgraft.get_nodes();"
```

4. **Keep the configuration consistent:** append
`node4=http://127.0.0.1:7004` to `pgraft.initial_cluster` on nodes 1
to 3 as well.

### Removing a Node

```sql
-- Connect to the leader
-- Remove the node
SELECT pgraft.remove_node(4);

-- Verify
SELECT * FROM pgraft.get_nodes();
```

### Leader Election Testing

Test automatic leader election by stopping the current leader:

```bash
# Find the current leader
psql -h 127.0.0.1 -p 5433 -U postgres -c "SELECT pgraft.is_leader(), pgraft.get_leader();"

# Stop the leader (replace with actual port)
/usr/local/pgsql.17/bin/pg_ctl -D /data/node1 stop

# Wait a few seconds, then check remaining nodes
psql -h 127.0.0.1 -p 5434 -U postgres -c "SELECT pgraft.is_leader(), pgraft.get_term();"
psql -h 127.0.0.1 -p 5435 -U postgres -c "SELECT pgraft.is_leader(), pgraft.get_term();"

# One should now be the leader with a higher term

# Restart the stopped node
/usr/local/pgsql.17/bin/pg_ctl -D /data/node1 -l /data/node1/logfile start

# It will automatically rejoin as a follower
```

### Log Replication Testing

Test log replication by performing operations:

```sql
-- Connect to the leader
psql -h 127.0.0.1 -p 5433 -U postgres

-- Create a test table
CREATE TABLE test_data (id SERIAL PRIMARY KEY, data TEXT, created_at TIMESTAMP DEFAULT NOW());

-- Insert some data
INSERT INTO test_data (data) VALUES ('Test entry 1'), ('Test entry 2'), ('Test entry 3');

-- Check that data is replicated to followers
-- (Connect to followers and verify the table exists)
```

## Monitoring and Maintenance

### Health Monitoring Script

Create a monitoring script:

```bash
#!/bin/bash
# monitor_cluster.sh

NODES=(5433 5434 5435)
CLUSTER_NAME="tutorial-cluster"

echo "=== pgraft Cluster Health Check ==="
echo "Cluster: $CLUSTER_NAME"
echo "Timestamp: $(date)"
echo ""

for port in "${NODES[@]}"; do
    echo "--- Node on port $port ---"
    
    # Check if PostgreSQL is running
    if pg_isready -h 127.0.0.1 -p $port > /dev/null 2>&1; then
        echo "PostgreSQL: ✓ Running"
        
        # Check pgraft status
        STATUS=$(psql -h 127.0.0.1 -p $port -U postgres -t -c "
            SELECT 
                CASE WHEN pgraft.is_leader() THEN 'LEADER' ELSE 'FOLLOWER' END,
                pgraft.get_term(),
                pgraft.get_leader()
        " 2>/dev/null)
        
        if [ $? -eq 0 ]; then
            echo "pgraft: ✓ $STATUS"
        else
            echo "pgraft: ✗ Not responding"
        fi
    else
        echo "PostgreSQL: ✗ Not running"
    fi
    echo ""
done

# Check cluster consistency
echo "--- Cluster Consistency ---"
LEADERS=$(for port in "${NODES[@]}"; do
    if pg_isready -h 127.0.0.1 -p $port > /dev/null 2>&1; then
        psql -h 127.0.0.1 -p $port -U postgres -t -c "SELECT pgraft.is_leader()::text" 2>/dev/null
    fi
done | grep -c true)

if [ "$LEADERS" -eq 1 ]; then
    echo "Leadership: ✓ Single leader detected"
elif [ "$LEADERS" -gt 1 ]; then
    echo "Leadership: ✗ Multiple leaders detected (split-brain)"
else
    echo "Leadership: ✗ No leader detected"
fi
```

Make it executable and run:

```bash
chmod +x monitor_cluster.sh
./monitor_cluster.sh
```

### Automated Backup with pgraft

Create a backup script that coordinates with the cluster:

```bash
#!/bin/bash
# backup_cluster.sh

BACKUP_DIR="/backups/pgraft"
DATE=$(date +%Y%m%d_%H%M%S)
CLUSTER_NAME="tutorial-cluster"

# Create backup directory
mkdir -p $BACKUP_DIR

# Find the current leader
LEADER_PORT=$(for port in 5433 5434 5435; do
    if psql -h 127.0.0.1 -p $port -U postgres -t -c "SELECT pgraft.is_leader()" 2>/dev/null | grep -q true; then
        echo $port
        break
    fi
done)

if [ -z "$LEADER_PORT" ]; then
    echo "Error: No leader found"
    exit 1
fi

echo "Backing up from leader on port $LEADER_PORT"

# Perform backup
pg_dump -h 127.0.0.1 -p $LEADER_PORT -U postgres \
    --format=custom \
    --compress=9 \
    --file="$BACKUP_DIR/backup_${CLUSTER_NAME}_${DATE}.dump" \
    --verbose

# Verify backup
if [ $? -eq 0 ]; then
    echo "Backup completed successfully: backup_${CLUSTER_NAME}_${DATE}.dump"
    
    # Clean up old backups (keep last 7 days)
    find $BACKUP_DIR -name "backup_${CLUSTER_NAME}_*.dump" -mtime +7 -delete
else
    echo "Backup failed"
    exit 1
fi
```

### Performance Monitoring

Create a performance monitoring script:

```bash
#!/bin/bash
# perf_monitor.sh

echo "=== pgraft Performance Metrics ==="
echo "Timestamp: $(date)"
echo ""

for port in 5433 5434 5435; do
    if pg_isready -h 127.0.0.1 -p $port > /dev/null 2>&1; then
        echo "--- Node on port $port ---"
        
        # Get cluster status
        psql -h 127.0.0.1 -p $port -U postgres -c "
            SELECT 
                node_id,
                current_term,
                leader_id,
                state,
                num_nodes,
                messages_processed,
                heartbeats_sent,
                elections_triggered
            FROM pgraft.get_cluster_status();
        " 2>/dev/null
        
        # Get log statistics
        psql -h 127.0.0.1 -p $port -U postgres -c "
            SELECT 
                log_size,
                last_index,
                commit_index,
                last_applied,
                replicated,
                committed,
                applied,
                errors
            FROM pgraft.log_get_stats();
        " 2>/dev/null
        
        echo ""
    fi
done
```

## Troubleshooting

### Common Issues and Solutions

#### 1. Extension Not Loading

**Symptoms:**
```
ERROR: extension "pgraft" is not available
```

**Solutions:**
```bash
# Check if extension is installed
ls -la $(/usr/local/pgsql.17/bin/pg_config --pkglibdir)/pgraft*

# Rebuild and reinstall
cd /path/to/pgraft
make clean
make PG_CONFIG=/usr/local/pgsql.17/bin/pg_config
sudo make install PG_CONFIG=/usr/local/pgsql.17/bin/pg_config

# Check shared_preload_libraries
psql -c "SHOW shared_preload_libraries;"
```

#### 2. Worker Not Starting

**Symptoms:**
```sql
SELECT pgraft.get_worker_state();
-- Returns: "STOPPED"
```

**Solutions:**
```bash
# Check PostgreSQL logs
tail -f /data/node1/logfile

# Restart PostgreSQL
/usr/local/pgsql.17/bin/pg_ctl -D /data/node1 restart

# Check if pgraft is in shared_preload_libraries
grep shared_preload_libraries /data/node1/postgresql.conf
```

#### 3. Network Connectivity Issues

**Symptoms:** no leader is elected, and the server log shows pgraft
failing to reach a peer.

**Solutions:**
```bash
# Test connectivity to node 2's raft peer port (not its PostgreSQL port)
nc -zv 127.0.0.1 7002

# Check firewall
sudo iptables -L

# Check that each node's raft peer listener is up
netstat -tln | grep 700
```

Also check that `pgraft.initial_cluster` and
`pgraft.initial_cluster_token` are identical on every node.

#### 4. Split-Brain Scenario

**Symptoms:**
```sql
-- Multiple nodes think they're leader
SELECT pgraft.is_leader() FROM (SELECT 5433 as port UNION SELECT 5434 UNION SELECT 5435) ports;
-- Returns multiple true values
```

**Solutions:**
```bash
# Stop all nodes
/usr/local/pgsql.17/bin/pg_ctl -D /data/node1 stop
/usr/local/pgsql.17/bin/pg_ctl -D /data/node2 stop
/usr/local/pgsql.17/bin/pg_ctl -D /data/node3 stop

# Wait 30 seconds

# Start nodes one by one with delays
/usr/local/pgsql.17/bin/pg_ctl -D /data/node1 -l /data/node1/logfile start
sleep 10
/usr/local/pgsql.17/bin/pg_ctl -D /data/node2 -l /data/node2/logfile start
sleep 10
/usr/local/pgsql.17/bin/pg_ctl -D /data/node3 -l /data/node3/logfile start
```

### Debug Mode

Enable debug mode for troubleshooting:

```sql
-- Enable debug logging
SELECT pgraft.set_debug(true);

-- Perform operations and check logs
SELECT pgraft.get_worker_state();
SELECT * FROM pgraft.get_queue_status();

-- Disable debug logging
SELECT pgraft.set_debug(false);
```

### Log Analysis

Key log patterns to look for:

```bash
# Successful operations
grep "pgraft: INFO" /data/node*/logfile

# Warnings
grep "pgraft: WARNING" /data/node*/logfile

# Errors
grep "pgraft: ERROR" /data/node*/logfile

# Leader elections
grep "election\|leader" /data/node*/logfile
```

## Best Practices

### 1. Cluster Design

- **Odd Number of Nodes**: Use 3, 5, or 7 nodes for optimal fault tolerance
- **Geographic Distribution**: Place nodes in different availability zones
- **Network Latency**: Keep inter-node latency under 100ms
- **Resource Allocation**: Ensure consistent resources across nodes

### 2. Configuration Management

- **Consistent Configuration**: Use identical settings across all nodes
- **Version Control**: Track configuration changes
- **Documentation**: Document all custom settings
- **Testing**: Test configuration changes in staging first

### 3. Monitoring and Alerting

- **Health Checks**: Implement automated health monitoring
- **Performance Metrics**: Track key performance indicators
- **Alert Thresholds**: Set appropriate alert levels
- **Response Procedures**: Define incident response procedures

### 4. Backup and Recovery

- **Regular Backups**: Schedule automated backups
- **Backup Testing**: Regularly test backup restoration
- **Point-in-Time Recovery**: Implement PITR capabilities
- **Disaster Recovery**: Plan for complete cluster failure

### 5. Security

- **Network Security**: Use firewalls and VPNs
- **Authentication**: Implement strong authentication
- **Encryption**: Encrypt data in transit and at rest
- **Access Control**: Implement principle of least privilege

### 6. Performance Optimization

- **Hardware Selection**: Choose appropriate hardware
- **Configuration Tuning**: Optimize for your workload
- **Monitoring**: Continuously monitor performance
- **Capacity Planning**: Plan for growth

This tutorial provides a comprehensive guide to setting up and managing a pgraft cluster. For additional information, refer to the main documentation and architecture guides.
