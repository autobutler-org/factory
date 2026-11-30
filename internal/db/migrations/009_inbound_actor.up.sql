-- Who sent an inbound event (#18). The API input adapter records every enqueue call in inbound_events under source
-- 'api', with the calling client or user here; a webhook delivery, authenticated by its signature, leaves it empty.
ALTER TABLE inbound_events ADD COLUMN actor text NOT NULL DEFAULT '';
