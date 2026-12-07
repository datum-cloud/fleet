package httpsboot

// The digests of the boot artifacts built by the publish run that built
// this binary: the loader, and the SHA256SUMS of the installer and of the
// burn-in image. The site image's build sets them at link time from the
// boot image that run published; see build/site-runtime.Dockerfile. A
// binary built any other way carries none.
var buildLoaderDigest, buildInstallerDigest, buildBurnInDigest string

// BuildDigests are the boot artifacts one publish run built, each as
// sha256:<hex> or empty.
type BuildDigests struct {
	Loader, Installer, BurnIn string
}

// Build is this binary's BuildDigests.
func Build() BuildDigests {
	return BuildDigests{Loader: buildLoaderDigest, Installer: buildInstallerDigest, BurnIn: buildBurnInDigest}
}
