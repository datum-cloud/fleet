# Acceptance tests

Required validation for the [Machine activity design](README.md). Inputs are
synthetic audit events and Kubernetes Events; names, users and times are
invented. Every item is implemented except the label stamp, the fold, actors
in the portal, after release, and logins removed; the event cases cover the
reasons Datum records today.

- **Every new rule:** Each audit and event rule has an activitytool case,
  generated with the rest. Event cases cover each reason with and without each
  annotation, a requester that is a person, a service account or absent, a
  label starting with a vowel, and a reinstall.
- **Records that must make no entry:** An Event from another reporting
  controller, an unknown reason or a status write makes no entry. A missing
  annotation never errors. A dry run and a refused request make none.
- **Requests without bodies:** A `Metadata`-level request reads the fallback
  sentence and names no Installation.
- **Customer words only:** No customer sentence contains "Fleet", an
  Installation name, a site, a Device or a controller name, checked over every
  case's output.
- **Label stamp:** Admission stamps the label from the customer's image, stamps
  the image name when the image has no label or cannot be read, and refuses a
  client value or a later change.
- **Event before status:** Against a real API server, the Event is written
  before the status write that records the fact.
- **One Event per fact:** A retry, a restarted handler and a failed status
  write produce one Event with one name and UID.
- **Activity outage:** A failed Event holds the status for 2 minutes and no
  longer, then the status is written and the failure logged.
- **Release order:** `Released` is written before the finalizer is removed.
  `DisksErased` is not written for a wipe whose evidence was not accepted.
- **Fold:** Each group and each reading rule, a request with no result, a
  result with no request, a superseded restart, a replaced install, and
  entries without bodies.
- **Actors in the portal:** "You" for the viewer's own rows; another person and
  a service account by name; Datum rows shown on the Machine page.
- **After release:** A released Machine's rows are found in the project's
  Activity by its name.
- **Logins removed:** The release row reads the same with and without the
  `logins-removed` rule.
