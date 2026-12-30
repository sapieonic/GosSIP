// Id patterns of api/schemas/common.json, checked before an id goes into a URL path.
export const BOOT_ID = /^boot_[0-9A-HJKMNP-TV-Z]{26}$/;
export const CALL_ID = /^call_[0-9A-HJKMNP-TV-Z]{26}$/;
export const TRUNK_ID = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/;
export const CONSUMER_ID = /^[a-z][a-z0-9-]{1,31}$/;
export const E164 = /^\+[1-9][0-9]{6,14}$/;
export const IDEMPOTENCY_KEY = /^[\x21-\x7E]{1,255}$/;
