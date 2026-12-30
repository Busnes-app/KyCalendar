# Everyday tasks

## Personal events

Sign in as an everyday user and select a calendar. The view switch shows a month, a week, a work week (Monday to Friday), a day or a list; the calendar opens on the view you chose last in that browser. Create an event with its date, time and time zone. When changing a recurring event, choose whether the change affects one occurrence or the series. Refresh after a conflict before retrying an edit, so you do not overwrite somebody else's change. On a hosted server, colleagues you share a calendar with or invite are found only by their main mailbox address, not by an alias or another address of theirs.

## Group calendars

Administrators manage group calendars and grants. Members receive reader, editor or manager access through their groups. A group calendar survives deletion of a directory group; its grants determine who can still reach it. Local groups are managed here; SCIM-owned groups are managed at their source.

## Device access and recovery

Use the web app on each device; server-side CalDAV and app passwords have been removed. On a single-tenant server, administrators configure the recovery key, destinations and schedule. On a multi-tenant server there is nothing to configure: its operator backs up the PostgreSQL database and the object storage ([Recovery](https://github.com/Busnes-app/KyCalendar/blob/main/docs/RECOVERY.md)). Consult the restore runbook before relying on a backup.
