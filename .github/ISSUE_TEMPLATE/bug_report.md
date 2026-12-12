---
name: Bug report
about: A wrong or missing dependency, a crash, or anything else that doesn't work
title: "fix: "
labels: bug
---

**What happened**

<!-- e.g. crossdep reports orders -> payments over http, but orders only publishes to a topic. -->

**What you expected**

**How to reproduce**

```sh
crossdep version
crossdep scan PATH --db crossdep.db
crossdep edge FROM TO --db crossdep.db   # for a wrong edge
```

<!-- A public repo and commit, or a small directory that shows the problem, helps most.
     Please don't paste secrets, .env files or private code. -->

**Environment**

- OS:
- How you installed crossdep (release binary, go install, source):
