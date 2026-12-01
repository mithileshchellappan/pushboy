DO $$
BEGIN
    LOCK TABLE users IN ACCESS EXCLUSIVE MODE;

    IF EXISTS (SELECT 1 FROM users WHERE traits <> '{}'::jsonb OR preferences <> '{}'::jsonb) THEN
        RAISE EXCEPTION 'cannot roll back tenant user properties while populated properties exist' USING ERRCODE = '55000';
    END IF;

    ALTER TABLE users DROP COLUMN traits, DROP COLUMN preferences;
END
$$;
