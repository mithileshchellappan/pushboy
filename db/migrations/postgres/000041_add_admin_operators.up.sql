CREATE TABLE admin_operators (
    name TEXT PRIMARY KEY CHECK (length(btrim(name)) BETWEEN 1 AND 160),
    login_digest BYTEA NOT NULL CHECK (octet_length(login_digest) = 32),
    session_digest BYTEA UNIQUE CHECK (octet_length(session_digest) = 32),
    session_expires_at TIMESTAMPTZ,
    CHECK ((session_digest IS NULL) = (session_expires_at IS NULL))
);

CREATE TABLE admin_tenant_memberships (
    operator_name TEXT NOT NULL REFERENCES admin_operators(name) ON DELETE CASCADE,
    tenant_id UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('admin', 'viewer')),
    PRIMARY KEY (operator_name, tenant_id)
);
