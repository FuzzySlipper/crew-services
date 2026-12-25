-- outcome_unknown says the adapter could not establish the native result, so
-- proof that turns up later may correct it to delivered. That is the only
-- change a terminal delivery accepts.
DROP TRIGGER deliveries_terminal_immutable;
CREATE TRIGGER deliveries_terminal_immutable
BEFORE UPDATE ON deliveries
WHEN OLD.state IN ('delivered','failed','expired','cancelled','outcome_unknown')
 AND NOT (OLD.state = 'outcome_unknown' AND NEW.state = 'delivered' AND NEW.delivery_id = OLD.delivery_id
  AND NEW.message_id = OLD.message_id AND NEW.native_attempt_ref = OLD.native_attempt_ref)
BEGIN SELECT RAISE(ABORT, 'terminal deliveries are immutable'); END;
