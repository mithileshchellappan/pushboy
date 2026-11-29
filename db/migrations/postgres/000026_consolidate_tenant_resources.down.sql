DO $$
BEGIN
    RAISE EXCEPTION 'cannot undo tenant resource consolidation; restore the pre-upgrade backup with its matching release'
        USING ERRCODE = '55000';
END
$$;
