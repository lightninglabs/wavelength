ALTER TABLE owned_receive_scripts
    ADD COLUMN single_use BOOLEAN NOT NULL DEFAULT FALSE;
