/**
 * Whether a detail's name says it holds a sign-in secret: on its own, so the connector's file readers can use it
 * without the rest of the contracts (the door is published, 34.5).
 */
export const SIGN_IN_SECRET =
  /pass(word|wd|code|phrase)|pass_?(hash|salt)|(^|[^a-z])(pwd|otp|salt|secret|api_?key)([^a-z]|$)|(^|[^a-z])(tokens?|credentials?)([^a-z]?(value|hash|secret|key|string|text|data|enc|encrypted|digest|code))?[0-9]*$|salted_?hash|pwd$|pwd_?(hash|salt)|hashed_?(pw|pwd)|secret_?(answer|key|word|code)|(client|app|api|shared|consumer|totp|mfa|otp|two_?factor)_?(secret|seed)|(access|refresh|auth|api|session|reset|bearer|login|remember|verification)_?token|private_?key|security_?stamp|recovery_?codes?|^(pin|hash|pw)$|(user|usr|login|logon|sign_?in|security|admin|account)_?(pin|hash|pw)([^a-z]|$)/i;

/** A name written in capitals inside ("PasswordHash", "userApiKey") as words apart, so the one pattern reads it. */
const apart = (name: string) => name.replace(/([a-z0-9])([A-Z])/g, "$1_$2");

/** Whether a detail's name says it holds a sign-in secret. */
export const holdsSignInSecret = (name: string): boolean => SIGN_IN_SECRET.test(name) || SIGN_IN_SECRET.test(apart(name));
