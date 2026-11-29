-- pending: a creator's new app, held until a platform admin approves provisioning it.
ALTER TABLE tenants DROP CONSTRAINT tenants_status_check;
ALTER TABLE tenants ADD CONSTRAINT tenants_status_check
    CHECK (status IN ('pending', 'provisioning', 'securing', 'ready', 'failed', 'deleting', 'deleted'));
