package main

import (
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
)

// An image's availability, as its copy in the project reported it when the
// provider published it. The publisher writes the copy's Available
// condition once, so a later withdrawal may not show; the service checks
// again when it runs a request.
const (
	imageAvailable = "Available"
	imageWithdrawn = "Withdrawn"
	imageUnknown   = "Unknown"
)

func availability(image *fleetv1.MachineImage) string {
	condition := apiMeta.FindStatusCondition(image.Status.Conditions, "Available")
	switch {
	case image.Status.Resolved == nil || condition == nil:
		return imageUnknown
	case condition.Status == metav1.ConditionTrue:
		return imageAvailable
	case condition.Status == metav1.ConditionFalse && condition.Reason == "Withdrawn":
		return imageWithdrawn
	}
	return imageUnknown
}

// takesSSHKeys reports whether the image can put SSH keys on its login
// user, by the service's own rule.
func takesSSHKeys(image *fleetv1.MachineImage) bool {
	return image.Status.Resolved != nil && catalog.TakesSSHKeys(*image.Status.Resolved) == nil
}

// imageSummary is "debian 12.8, amd64, UEFI", or "" when the image is not
// resolved.
func imageSummary(image *fleetv1.MachineImage) string {
	d := image.Status.Resolved
	if d == nil {
		return ""
	}
	return fmt.Sprintf("%s %s, %s, %s", d.Family, d.Version, d.Architecture, strings.Join(d.FirmwareModes, ","))
}

// newImagesCommand returns "datumctl metal images".
func newImagesCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "images",
		Short: "List the OS images published to the project",
	}
	markCheckOnly(cmd)
	cmd.AddCommand(newImagesListCommand(), newImagesGetCommand())
	return cmd
}

func newImagesListCommand() *cobra.Command {
	var opts apiOptions
	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List the OS images published to the project",
		Example: "  datumctl metal images list",
		Args:    exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			output, err := checkOutput(cmd)
			if err != nil {
				return err
			}
			c, err := opts.client(cmd)
			if err != nil {
				return err
			}
			var list fleetv1.MachineImageList
			if err := c.List(cmd.Context(), &list, client.InNamespace(opts.namespace)); err != nil {
				return fmt.Errorf("listing images: %w", err)
			}
			// A project holds copies; a provider definition is not one to
			// install from here.
			list.Items = slices.DeleteFunc(list.Items, func(image fleetv1.MachineImage) bool { return image.Spec.Source == nil })
			slices.SortFunc(list.Items, func(a, b fleetv1.MachineImage) int { return strings.Compare(a.Name, b.Name) })
			if output != "table" {
				for index := range list.Items {
					typed(&list.Items[index], "MachineImage")
				}
				return printObject(cmd.OutOrStdout(), output, typed(&list, "MachineImageList"))
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tFAMILY\tVERSION\tARCH\tFIRMWARE\tLOGIN\tAVAILABLE")
			for index := range list.Items {
				image := &list.Items[index]
				family, version, arch, firmware, login := "-", "-", "-", "-", "-"
				if d := image.Status.Resolved; d != nil {
					family, version, arch, firmware = orDash(d.Family), orDash(d.Version), orDash(d.Architecture), orDash(strings.Join(d.FirmwareModes, ","))
					if takesSSHKeys(image) {
						login = d.LoginUser
					}
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", image.Name, family, version, arch, firmware, login, availability(image))
			}
			return tw.Flush()
		},
	}
	opts.register(cmd)
	return cmd
}

func newImagesGetCommand() *cobra.Command {
	var opts apiOptions
	cmd := &cobra.Command{
		Use:     "get IMAGE",
		Short:   "Show one OS image",
		Example: "  datumctl metal images get debian-12",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := checkOutput(cmd)
			if err != nil {
				return err
			}
			c, err := opts.client(cmd)
			if err != nil {
				return err
			}
			image, err := getImage(cmd, c, opts.namespace, args[0])
			if err != nil {
				return err
			}
			if output != "table" {
				return printObject(cmd.OutOrStdout(), output, typed(image, "MachineImage"))
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintf(tw, "Image:\t%s\n", image.Name)
			if d := image.Status.Resolved; d != nil {
				fmt.Fprintf(tw, "Family:\t%s\n", orDash(d.Family))
				fmt.Fprintf(tw, "Version:\t%s\n", orDash(d.Version))
				fmt.Fprintf(tw, "Architecture:\t%s\n", orDash(d.Architecture))
				fmt.Fprintf(tw, "Firmware:\t%s\n", orDash(strings.Join(d.FirmwareModes, ", ")))
				login := "none: this image takes no SSH keys"
				if takesSSHKeys(image) {
					login = d.LoginUser
				}
				fmt.Fprintf(tw, "Login user:\t%s\n", login)
				fmt.Fprintf(tw, "Digest:\t%s\n", orDash(d.Digest))
			} else {
				fmt.Fprintf(tw, "Details:\t- (the provider has not finished publishing this image)\n")
			}
			fmt.Fprintf(tw, "Available:\t%s\n", availability(image))
			return tw.Flush()
		},
	}
	opts.register(cmd)
	return cmd
}

// getImage reads one image of the project, with a refusal a person reads
// when there is none.
func getImage(cmd *cobra.Command, c client.Client, namespace, name string) (*fleetv1.MachineImage, error) {
	image := &fleetv1.MachineImage{}
	if err := c.Get(cmd.Context(), client.ObjectKey{Namespace: namespace, Name: name}, image); apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("image %q is not published to this project; list the images with: datumctl metal images list", name)
	} else if err != nil {
		return nil, fmt.Errorf("reading image %q: %w", name, err)
	}
	if image.Spec.Source == nil {
		return nil, fmt.Errorf("image %q is a provider definition, not an image published to this project", name)
	}
	return image, nil
}
