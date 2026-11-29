# JMAP backend preview

EWSGo connects a personal JMAP Mail account to EWS. The gateway uses JMAP Core
and Mail for discovery, folder and message reads, blob downloads and native
synchronization. It can also submit MIME and retain a copy in Sent when the
account advertises JMAP Submission. Optional CalDAV and CardDAV endpoints
provide personal calendars and contacts.
See [RFC 8620](https://www.rfc-editor.org/rfc/rfc8620) and
[RFC 8621](https://www.rfc-editor.org/rfc/rfc8621).

## Cyrus prerequisites

Configure Cyrus IMAP and provision the mailbox before configuring EWSGo.

- **Mailbox access.** Enable Cyrus HTTPS and add `jmap` to `httpmodules` in
  `imapd.conf`. From the EWSGo host, verify that the Session URL accepts the
  intended account's HTTP Basic credentials over TLS and advertises JMAP Core
  and Mail with a personal primary mail account.
  [Cyrus HTTP modules](https://www.cyrusimap.org/3.10/imap/download/installation/manage-dav.html)
- **Outgoing mail.** Configure Cyrus to hand mail to an SMTP server, for example
  with `smtp_backend: host` and `smtp_host`. Verify JMAP Submission with the
  intended sender identity and writable Drafts and Sent folders. EWSGo submits
  through JMAP. Cyrus handles the SMTP handoff.
  [Cyrus SMTP settings](https://www.cyrusimap.org/3.10/imap/reference/manpages/configs/imapd.conf.html)
- **Incoming mail.** Configure an SMTP server such as Postfix to accept mail
  for the domain and deliver it to Cyrus via LMTP. Verify that a test message
  reaches the Cyrus Inbox before testing EWS synchronization.
  [Cyrus LMTP server](https://www.cyrusimap.org/3.10/imap/reference/manpages/systemcommands/lmtpd.html)

- **Calendars and contacts.** Add `caldav` and `carddav` to Cyrus
  `httpmodules` and provision writable personal collections. Verify discovery
  through the two DAV URLs as the mailbox owner.
  [Cyrus DAV configuration](https://www.cyrusimap.org/3.10/imap/download/installation/manage-dav.html)
- **Meeting requests and replies.** Enable Cyrus CalDAV scheduling and
  configure inbound iMIP processing (for example through the Cyrus Sieve
  `processimip` extension). Test delivery to the attendee calendar and the
  outbound SMTP handoff before testing meeting replies through the gateway.
  [Cyrus scheduling](https://www.cyrusimap.org/3.10/imap/download/installation/http/caldav.html)

## Configuration

Select JMAP in the YAML configuration with a Session URL. The Session endpoint,
the API and the blob download endpoint must have the same HTTPS origin. The
gateway uses the operating system trust store for the backend certificate.
The server must accept HTTP Basic authentication over TLS and advertise a
personal primary account for JMAP Mail. Absolute and relative Session URLs
for API, download and upload are supported within the same origin. The adapter
also accepts address-shaped account and identity IDs, as observed on Cyrus.

```yaml
listen: "127.0.0.1:8443"
jmap-session-url: https://mail.example.org/.well-known/jmap
# Optional personal groupware:
# caldav-url: https://mail.example.org/.well-known/caldav
# carddav-url: https://mail.example.org/.well-known/carddav
tls-cert: /etc/ewsgo/fullchain.pem
tls-key: /etc/ewsgo/key.pem
store-path: /var/lib/ewsgo/ewsgo.db
```

Configure one backend per gateway process. In MailCraft use the EWS URL
`https://<gateway>/EWS/Exchange.asmx` and the JMAP account credentials.
Keep the same SQLite database and Session URL across restarts to preserve EWS
IDs and sync cursors. The gateway authenticates each EWS request with the
JMAP server.

Use discovery URLs on the same HTTPS origin as the JMAP Session endpoint.
EWSGo uses the authenticated principal's native collections. Keep the
backend URLs and SQLite database stable across gateway restarts.

## Classic Outlook with Cyrus

Use the HTTPS, Autodiscover and MAPI/HTTP settings in the
[Outlook setup guide](zimbra.md#classic-outlook). Replace `zimbra-origin`
with `jmap-session-url` and configure the DAV endpoints needed by the test.
Keep the deployment UUID and SQLite database for the profile. In Outlook
use an isolated test profile that adds the account as Microsoft Exchange.

## Synchronization

One JMAP Email may belong to multiple Mailboxes. EWSGo assigns a distinct EWS
item ID to each folder membership. Removing one membership invalidates only
that folder's ID. Each synchronization follows the native `Mailbox/changes` and `Email/changes`
cursors. EWSGo reads the affected emails and verifies the final server states
before committing the cursor and the journal together. A complete paginated
snapshot establishes the initial state and recovers an expired cursor.

The preview covers the folder tree, normal email synchronization and raw MIME
up to 1 MiB per message. Native attachment descriptors and decoded bytes are
available to the backend contract. MailCraft downloads attachments from MIME
fetched through EWS. The adapter scans up to 1,000 folders, 10,000 emails and
20,000 folder memberships per account. Newly visible folders with existing
messages can trigger a full scan.

## Submission and limits

EWS `CreateItem SendAndSaveCopy` accepts full MIME containing a valid
`Message-ID` and a From address matching a declared JMAP identity. The JMAP
account must be writable and capable of submission, with writable Drafts and
Sent roles. EWSGo uploads the MIME, imports a temporary draft, then requests
submission and a Sent copy. A successful response confirms both JMAP
acknowledgments. An ambiguous response prevents further dispatch using that
Message-ID. Repeating an acknowledged request with the same MIME returns its
recorded result. Reusing the Message-ID with changed MIME returns a conflict.

The experimental Outlook profile can create and update drafts and submit
through JMAP. Editing a draft may replace its native JMAP Email ID. EWSGo
keeps the Outlook ID stable using SQLite. An interrupted replacement can
leave two native versions until reconciliation.

## Qualification and limits

Cyrus IMAP 3.10.2 on Debian 13 was tested with JMAP Mail and Submission,
CalDAV and CardDAV, and separate SMTP/LMTP delivery.

- MailCraft verified multipart mail and attachment download, independent
  folder memberships and EWS synchronization after restart. JMAP Submission
  produced one SMTP delivery and one Sent copy. Replaying the same MIME
  produced no second delivery.
- EWS exercised personal contacts and calendars, including a recurring-event
  exception and reuse of synchronization cursors after reopening SQLite.
  A development build of MailCraft also verified contact and calendar edits.
- Classic Outlook in online mode displayed Calendar and reopened a modified
  occurrence. In cached mode it created a contact and sent Accept, Tentative
  and Decline replies from Inbox invitations. Each reply produced one SMTP
  iMIP message and the matching participation status in native CalDAV.
- After sending a reply in cached Outlook, filing the original invitation
  can fail with `0x80040102` and leave it in the server Inbox. Creating a
  contact in online Outlook can crash the client. Shared groupware and
  general-purpose JMAP write compatibility remain outside this qualification.

## Reproduce the checks

```sh
go test ./internal/service -run TestJMAPPersistsMembershipAcrossRestart -v
```

The test uses an independent JMAP fixture over TLS, exercises pagination,
rejects an incomplete snapshot, drops a native delta response mid-pagination
and reuses EWS sync cursors after reopening SQLite and recreating the gateway
handler. It verifies that a routine delta avoids enumerating emails. The MIME for the surviving EWS ID
is compared byte for byte. Set `EWSGO_TEST_MAILCRAFT_RUNNER` to the absolute path
of the built [MailCraft EWS host](../harness/mailcraft/build.py) to also run the
test with `/usr/bin/mailcraft-cli` and verify the contents of its local store.
For the shared suite and instructions to add another backend, see
[Backend contract v1](backend-contract-v1.md). To reproduce the live MailCraft
cycle, run the MailCraft harness with `--profile jmap-network`, the EWS URL, the synthetic
account credentials, the gateway CA and a persistent `--store`. Create a
message with two memberships through JMAP Mail. Remove just one membership
with an `Email/set` patch, restart the same gateway with the same SQLite
file, and rerun the harness on the same store. The results should show
the removed placement and leave the surviving message ID intact.

For live DAV and EWS coverage, use a dedicated Cyrus test mailbox with a
writable calendar and address book. Use a private credentials file in the
[Mail conformance format](backend-contract-v1.md#running-the-live-mail-profile)
with the JMAP Session URL, and supply the CA. The tests create uniquely
identified appointments and contacts and clean up their test resources.

```sh
EWSGO_CONFORMANCE_DAV_CREDENTIALS=/private/cyrus.env \
EWSGO_CONFORMANCE_DAV_CA=/private/cyrus-ca.pem \
go test ./internal/backend/dav ./internal/service -run '^TestLiveCyrus' -count=1
```
