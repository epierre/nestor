# email-owner-intake Delta Specification

## ADDED Requirements

### Requirement: Tier 2 trusted-contact delegation dispatch
When an arriving `assistant` message passes loop filtering and cryptographic DKIM verification (`d=` aligned to a single `From:` address) but `From:` is not in the Tier 1 owner allowlist, `nestor` SHALL check `trusted_email_contacts` for that `user_id` and, if an enabled contact matches, dispatch the event to the isolated Tier 2 receptionist handler instead of rejecting it; unallowlisted or DKIM-failed senders MUST remain Tier 3 and be rejected silently.

#### Scenario: Aligned DKIM from enabled trusted contact enters Tier 2 receptionist loop
- **WHEN** an arriving `assistant` message has a passing DKIM signature with `d=` aligned to `From: contact@example.com` and `contact@example.com` is enabled in user A's `trusted_email_contacts`
- **THEN** `nestor` dispatches the event to the isolated Tier 2 receptionist handler scoped to user A

#### Scenario: Disabled trusted contact or unaligned DKIM is rejected silently as Tier 3
- **WHEN** `contact@example.com` is disabled in `trusted_email_contacts` or fails DKIM domain alignment
- **THEN** `nestor` marks the event `rejected`, clears `raw_message`, invokes neither the owner nor receptionist agent loop, and sends zero replies
