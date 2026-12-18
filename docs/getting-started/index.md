
# Getting Started with pgraft

Welcome! This section will help you get up and running with **pgraft**.

## What is pgraft?

**pgraft** is a PostgreSQL extension for Raft leader election and a replicated
key/value store. The Raft group does not replicate PostgreSQL tables or SQL
and does not manage PostgreSQL failover. See the
[operational limits](../operations/limits.md) before using pgraft alongside
PostgreSQL replication.

## Quick Navigation

- [Install pgraft](installation.md){ .md-button .md-button--primary }
- [Quick Start Guide](quick-start.md){ .md-button }
- [Complete Tutorial](../user-guide/tutorial.md)
- [Configuration Reference](../user-guide/configuration.md)
- [Cluster Operations](../user-guide/cluster-operations.md)

## Prerequisites

- **PostgreSQL 15 – 18** with development headers
- **Go 1.23+** for building
- **GCC** or compatible C compiler
- **Basic knowledge** of PostgreSQL and distributed systems

## Learning Path

1. **Installation** — Get pgraft installed on your system
2. **Quick Start** — Create your first 3-node cluster
3. **Tutorial** — Learn all features in depth
4. **Configuration** — Understand all available settings
5. **Operations** — Learn monitoring and maintenance

## System Requirements

**Minimum:**
- **CPU**: 2 cores per node
- **RAM**: 4GB per node
- **Disk**: 10GB free space per node
- **Network**: Reliable connectivity between nodes

**Recommended for Production:**
- **CPU**: 4+ cores per node
- **RAM**: 16GB+ per node
- **Disk**: SSD or NVMe storage
- **Network**: 1 Gbps with <10ms latency between nodes

## Next Steps

- **New to pgraft?** Start with [Installation](installation.md)
- **Want to test quickly?** Jump to [Quick Start](quick-start.md)
- **Need detailed guidance?** Check the [Complete Tutorial](../user-guide/tutorial.md)

## Support & Community

- **Documentation**: You're reading it!
- **Issues**: [GitHub Issues](https://github.com/pgelephant/pgraft/issues)
- **Source Code**: [GitHub Repository](https://github.com/pgelephant/pgraft)

