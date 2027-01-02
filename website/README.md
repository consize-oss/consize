# Consize landing page

A standalone, responsive marketing page. It does not change the dashboard,
authentication, backend, runtime configuration or application data.

## Preview

From the repository root:

```sh
python3 -m http.server 3031 --bind 127.0.0.1 --directory website
```

Open http://127.0.0.1:3031. Deploy the static files in `website` with any static
web host; no build step or server-side dependency is required.

## Behavior

- Responsive navigation and keyboard-accessible recommendation/install tabs.
- Persistent dark/light appearance and reduced-motion support.
- Copyable, version-labelled installation commands from the project README.
- Documentation, repository, security, license and contribution links.
- Locally served Inter and Geist Mono fonts, with their bundled licenses.
- The existing documentation logo is reused without modification.

The product panel is explicitly illustrative. It does not claim measured savings,
customers, integrations or certifications that the product has not established.
Released v0.2 installation is distinguished from the v0.3 development path.
Review release copy and installation commands when publishing a new version.
