# action-approval Delta Specification

## ADDED Requirements

### Requirement: Telegram approval gate for trusted-contact meeting bookings
`propose_trusted_meeting` (`risk: critical`, Decision B1) SHALL propose a pending action whose approval card is delivered to the owning user's Telegram DM showing the trusted contact's name/email, proposed start/end time, meeting title, and confirmation reply summary, and MUST execute calendar event creation and the confirmation email to the contact's thread ONLY when the owner taps Approve in Telegram.

#### Scenario: Owner approves trusted-contact meeting card in Telegram
- **WHEN** a Tier 2 receptionist turn calls `propose_trusted_meeting` and the owner taps Approve on the Telegram DM card
- **THEN** no calendar event or confirmation email is sent during the email turn, and upon approval `nestor` creates the calendar event and sends the confirmation reply to the contact's thread once

#### Scenario: Owner rejects or expires trusted-contact meeting card
- **WHEN** the owner taps Reject on a `propose_trusted_meeting` card or the card expires
- **THEN** zero calendar events are created and zero confirmation emails are sent to the trusted contact
