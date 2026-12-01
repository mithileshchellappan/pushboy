ALTER TABLE users
    ADD COLUMN traits JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN preferences JSONB NOT NULL DEFAULT '{}',
    ADD CONSTRAINT users_traits_check CHECK (
        jsonb_typeof(traits) = 'object' AND octet_length(traits::text) <= 8192
    ),
    ADD CONSTRAINT users_preferences_check CHECK (
        jsonb_typeof(preferences) = 'object' AND octet_length(preferences::text) <= 8192
    );
