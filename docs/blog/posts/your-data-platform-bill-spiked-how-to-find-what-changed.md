---
date: 2026-12-7
image: assets/blog/your-data-platform-bill-spiked-how-to-find-what-changed.png
categories:
  - Guides
authors:
  - Ujunwa Njoku
slug: your-data-platform-bill-spiked-how-to-find-what-changed
description: >
  When your data platform bill jumps, start by working out whether you used more
  or each unit cost more. Here is a five-step way to find what changed, where to
  look on three common platforms, and what to record for next time.
---

# Your Data Platform Bill Spiked. How to Find What Changed
![how to verify a cost change was safe](../../assets/blog/your-data-platform-bill-spiked-how-to-find-what-changed.png)

<!-- more -->

A data platform bill goes up when you used more, when each unit cost more, or
both. Expiring credits or discounts, price changes, and one-time charges can also
move it. The fix is different for each, so working out which one applies is the
first step.

This article gives you a way to narrow it down in five steps, shows where to look
on three common platforms, and covers what to record so the next spike is quicker
to explain.

1. Find the day it jumped. Look at daily cost, not the monthly total, and split it
   by whatever you're billed on: warehouse, job, project, or user. The first day
   that line moves is the date to explain. Use complete days only. Usage data
   arrives late, so the most recent day can look lower than it really is.
2. Work out whether usage or unit cost moved. Compare volume before and after:
   queries, jobs, bytes scanned, run time. If volume was flat but cost rose, each
   unit got more expensive, for example through a bigger size, more compute running,
   or longer runtimes. If volume rose, ask what's new.
3. Line up the date with changes. Look at deploys, config changes such as sizes,
   schedules, and retention settings, new jobs, new users or dashboards, and new
   features. Use whatever change record you have.
4. Check the likely causes. Repeated or retried jobs, a job that now runs more
   often or takes longer, compute that was resized, new users or dashboards,
   background features, growth in stored data, and new workloads can all raise a
   bill.
5. Confirm the cause. If you fix or reverse the change, cost for that unit should
   move back toward its earlier level, after allowing for any change in volume. If
   it doesn't, you may have found a coincidence.

The views you need differ by platform, but each one has a view that shows usage by
day and one that shows it by job or query.

On Snowflake, the warehouse metering history view shows credits per warehouse by
the hour, with a delay of
[up to 3 hours](https://docs.snowflake.com/en/sql-reference/account-usage/warehouse_metering_history),
or up to 6 hours for the cloud services column. That view can show more credits
than you were billed because of an adjustment for cloud services, so use the daily
metering history view when you compare with an invoice. The query attribution
history view gives the
[compute cost of queries](https://docs.snowflake.com/en/sql-reference/account-usage/query_attribution_history)
for the last 365 days, with a hash you can use to group repeats of the same query.
Its delay is up to 8 hours. It leaves out warehouse idle time, queries shorter than
about 100 milliseconds, and adaptive warehouses, which have their own per-query
view. It also leaves out cloud services, serverless features, storage, data
transfer, and AI service costs, so a spike from one of those won't show up there.
Serverless tasks and AI functions have their own usage views. You can work out idle
time as compute credits minus the credits attributed to queries.

On BigQuery, the
[jobs view](https://cloud.google.com/bigquery/docs/information-schema-jobs)
holds job history for the past 180 days, including who ran each job and, for
on-demand pricing, the bytes billed. If you pay for capacity instead, bytes billed
is informational and slot time shows what a job used. When you add up costs,
exclude script jobs or some values are counted twice. Billing data is a separate
source. The
[detailed billing export to BigQuery](https://docs.cloud.google.com/billing/docs/how-to/export-data-bigquery-tables/detailed-usage)
has resource-level cost, but it arrives at regular intervals with no latency
guarantee. If you haven't turned it on, history starts when you do, or from the
start of the previous month if you choose a multi-region dataset. Turn it on before
you need it.

On Databricks, the
[billable usage system table](https://docs.databricks.com/en/admin/system-tables/billing)
records usage in DBUs with the job, cluster, or warehouse behind it, the identity
that ran it, and your tags. Records are typically available within 12 hours. The
table includes corrections, so add up the quantities instead of reading single rows.
The job ID is filled in for serverless jobs and job compute, but not for all-purpose
compute. On classic compute, the cloud provider
[bills the virtual machines separately](https://community.databricks.com/t5/technical-blog/a-practical-guide-to-serverless-migrations/ba-p/121745),
so a change can show up in one bill and not the other.

How well you can answer "what changed" depends on what you recorded beforehand.
These habits help:

- Tag or label jobs, warehouses, and projects by team, so each cost has an owner.
- Keep a change log with the date, what changed, and who changed it.
- Set an alert on daily cost for each unit, such as each warehouse or job, not only
  on the monthly total.
- When you find a cause, write down the date, the unit, the cause, the fix, and how
  you confirmed it.

We're building Consize, an open-source tool for making cost changes safer. It isn't
launched yet, and it doesn't cover data warehouses or lakehouses today.
See [GitHub](https://github.com/consize-oss/consize).
