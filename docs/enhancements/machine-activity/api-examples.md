# Complete API examples

These proposed objects accompany the [Machine activity design](README.md#api-design).
Names, UIDs and times are synthetic. The design owns field meanings and rules.

- [Failed install Event](#failed-install-event)
- [Erase Event](#erase-event)
- [Result entry](#result-entry)

## Failed install Event

```yaml
apiVersion: events.k8s.io/v1
kind: Event
metadata:
  name: db-2.a41f0c9d2e7b6358
  namespace: default
  uid: 3c2b1a09-8f7e-5d6c-9b4a-1e2f3d4c5b6a
  annotations:
    metal.datumapis.com/requester: alice@example.com
    metal.datumapis.com/requester-uid: user-3f9a
    metal.datumapis.com/image-display-name: Ubuntu 24.04
    metal.datumapis.com/reinstall: "false"
    metal.datumapis.com/steps: '[{"name":"WaitingForSite","state":"Done"},{"name":"PreparingServer","state":"Done"},{"name":"StartingInstaller","state":"Failed"}]'
regarding: {apiVersion: metal.datumapis.com/v1alpha1, kind: Machine, name: db-2, uid: 1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d}
related: {apiVersion: metal.datumapis.com/v1alpha1, kind: Installation, name: db-2-m4q8r, uid: 5d4c3b2a-1f0e-4d9c-8b7a-6f5e4d3c2b1a}
reason: InstallFailed
type: Warning
note: Ubuntu 24.04 install failed.
reportingController: metal.datumapis.com/platform
reportingInstance: metal.datumapis.com/platform
eventTime: "2026-12-24T15:02:40.000000Z"
```

## Erase Event

```yaml
apiVersion: events.k8s.io/v1
kind: Event
metadata:
  name: web-1.77e3b0a95c1d2f48
  namespace: default
  uid: 8b7a6f5e-4d3c-5b2a-9f1e-0d9c8b7a6f5e
  annotations:
    metal.datumapis.com/steps: '[{"name":"Preparing","state":"Done"},{"name":"StartingEraser","state":"Done"},{"name":"Erasing","state":"Done"},{"name":"Verifying","state":"Done"}]'
regarding: {apiVersion: metal.datumapis.com/v1alpha1, kind: Machine, name: web-1, uid: 0b6d9c4e-1f2a-4c3d-8e5f-7a9b0c1d2e3f}
reason: DisksErased
type: Normal
note: The disks were erased.
reportingController: metal.datumapis.com/platform
reportingInstance: metal.datumapis.com/platform
eventTime: "2026-12-27T09:14:05.000000Z"
```

## Result entry

The Activity Milo makes from the failed install Event:

```yaml
apiVersion: activity.miloapis.com/v1alpha1
kind: Activity
spec:
  summary: alice@example.com started an Ubuntu 24.04 install on db-2 · Install failed
  changeSource: system
  actor: {type: controller, name: metal.datumapis.com/platform}
  resource: {apiGroup: metal.datumapis.com, kind: Machine, name: db-2, uid: 1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d}
  related:
    - {apiGroup: metal.datumapis.com, kind: Installation, name: db-2-m4q8r, uid: 5d4c3b2a-1f0e-4d9c-8b7a-6f5e4d3c2b1a}
  links:
    - marker: alice@example.com
      resource: {apiGroup: iam.miloapis.com, kind: User, name: user-3f9a}
    - marker: Ubuntu 24.04
      resource: {apiGroup: metal.datumapis.com, kind: Installation, name: db-2-m4q8r, uid: 5d4c3b2a-1f0e-4d9c-8b7a-6f5e4d3c2b1a}
    - marker: db-2
      resource: {apiGroup: metal.datumapis.com, kind: Machine, name: db-2, uid: 1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d}
  tenant: {type: project, name: project-a}
  origin: {type: event, id: 3c2b1a09-8f7e-5d6c-9b4a-1e2f3d4c5b6a}
```

The portal folds it under "You started an Ubuntu 24.04 install on db-2", so the
row reads "You started an Ubuntu 24.04 install on db-2 · Install failed".
