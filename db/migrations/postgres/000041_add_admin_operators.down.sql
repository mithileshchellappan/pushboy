DO $$
BEGIN
    LOCK TABLE admin_operators, admin_tenant_memberships IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM admin_operators) THEN
        RAISE EXCEPTION 'cannot downgrade while operator records exist; keep schema 41 to retain operator access' USING ERRCODE = '55000';
    END IF;
    DROP TABLE admin_tenant_memberships;
    DROP TABLE admin_operators;
END
$$;
