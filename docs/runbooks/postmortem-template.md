# Postmortem: <short title>

- **Incident ID:**
- **Date:**
- **Severity:** P1 | P2
- **Duration:** <start> to <end> (UTC), <total>
- **Author:** · **Reviewers:**
- **Status:** Draft | Reviewed | Actions complete

This review is blameless. It describes what the system and the process allowed to happen, not who made a mistake.

## Summary

Two or three sentences: what broke, who was affected, and how it was resolved.

## Impact

- Customers and features affected (counts, not names):
- Mail delayed, bounced, or lost (numbers, and how they were measured):
- SLOs affected and error budget consumed:
- Data exposure: none | describe (this triggers [COMPLIANCE.md §5](../COMPLIANCE.md#5-security-incidents--breach-notification))

## Timeline (UTC)

| Time | Event |
| :--- | :--- |
| | First customer impact |
| | Detected (alert name, or reported by) |
| | Acknowledged |
| | Mitigated |
| | Resolved |

Time to detect: · Time to mitigate: · Time to resolve:

## Root cause

What happened, technically, in the order it happened. Link traces, dashboards, and the pull requests involved.

## Contributing factors

Conditions that made the incident possible, slower to detect, or harder to fix.

## What went well

## What went badly

## Where we were lucky

## Action items

| # | Action | Type (prevent / detect / mitigate / process) | Owner | Issue | Due |
| :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | | | | | |

Every incident produces at least one **detect** or **prevent** action, and the runbook used is updated in the same pull request as this document.
