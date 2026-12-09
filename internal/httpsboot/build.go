package httpsboot

// The digests of the boot artifacts built by the publish run that built
// this binary: the loader, and the SHA256SUMS of the installer. The site
// image's build sets them at link time from the boot image that run
// published; see build/site-runtime.Dockerfile. A binary built any other
// way carries none. The burn-in image's digest is a label on the site
// image only: a site takes it from each plan, and never from its build.
var buildLoaderDigest, buildInstallerDigest string

// BuildDigests are the boot artifacts one publish run built, each as
// sha256:<hex> or empty.
type BuildDigests struct {
	Loader, Installer string
}

// Build is this binary's BuildDigests.
func Build() BuildDigests {
	return BuildDigests{Loader: buildLoaderDigest, Installer: buildInstallerDigest}
}
