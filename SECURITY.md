# Security Policy

## Supported Versions

pgraft follows the same support policy as PostgreSQL:

| Version | Supported          |
| ------- | ------------------ |
| 2.2     | :white_check_mark: |
| 2.1     | :x: Upgrade to 2.2 |
| 2.0     | :x: Upgrade to 2.2 |
| 1.0     | :white_check_mark: |
| < 1.0   | :x:                |

## Reporting a Vulnerability

We take the security of pgraft seriously. If you believe you have found a security vulnerability, please report it to us as described below.

### Please DO NOT:
- Open a public GitHub issue
- Discuss the vulnerability in public forums
- Create pull requests that might reveal the issue

### Please DO:
- **Email**: Send a detailed report to security@pgelephant.com
- **Include**:
  - Description of the vulnerability
  - Steps to reproduce
  - Potential impact
  - Suggested fix (if you have one)
  - Your contact information

### What to expect:
- **Acknowledgment**: We will acknowledge receipt within 24 hours
- **Initial Assessment**: We will provide an initial assessment within 5 business days
- **Updates**: We will provide updates on the status every 5 business days
- **Resolution**: We will work with you to resolve the issue and coordinate disclosure

### Security Best Practices

When using pgraft in production:
- Keep PostgreSQL and pgraft updated to the latest versions
- Use strong passwords, and SSL/TLS for PostgreSQL client connections
- Restrict network access to cluster nodes
- Follow PostgreSQL security hardening guidelines
- Monitor logs for suspicious activity
- Use firewall rules to limit access
- Regularly audit cluster configuration

## Security Considerations

### Cluster Communication
- pgraft nodes communicate over TCP on the raft peer port given in
  `pgraft.listen_peer_urls`
- Peers authenticate each other with an HMAC handshake keyed by
  `pgraft.initial_cluster_token`, which has no default; use a long, random
  token, such as the output of `openssl rand -hex 32`, identical on
  every node, and keep it out of world-readable files. Only superusers
  and roles with the privileges of `pg_read_all_settings` can read it
- Raft traffic is encrypted only when TLS is configured: set
  `pgraft.cert_file`, `pgraft.key_file` and `pgraft.trusted_ca_file` on
  every node, and `pgraft.client_cert_auth` so that peers must present a
  certificate from the cluster's certificate authority
- Without TLS, allow the peer port only from the cluster's nodes, and
  use network isolation (VPN, private networks) or network-level
  encryption where traffic crosses untrusted networks

### Database Access Control
- Use PostgreSQL's role-based access control (RBAC)
- pgraft's read-only functions and etcd-compatible views are granted to
  `PUBLIC`; functions that change cluster or key/value state are not, and
  should be granted only to the roles that need them
- Follow the principle of least privilege

### Data Persistence
- pgraft stores raft state and the key/value store in `pgraft.data_dir`
- Keep that directory outside the PostgreSQL data directory, owned by
  the PostgreSQL operating system user with mode 700
- Regular backups of both PostgreSQL and pgraft state

## Known Security Limitations

Currently, pgraft:
- Does not encrypt inter-node communication unless TLS is configured,
  and reads certificates only at startup
- Does not check certificate revocation lists or restrict peer
  certificates by common name
- Without TLS, authenticates peers only with the shared cluster token
- Relies on PostgreSQL's authentication and authorization for SQL access

## Additional Resources

- [PostgreSQL Security Best Practices](https://www.postgresql.org/docs/current/security.html)
- [PostgreSQL pg_hba.conf Configuration](https://www.postgresql.org/docs/current/auth-pg-hba-conf.html)
