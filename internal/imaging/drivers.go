package imaging

// bootStorageDrivers are disk controller drivers that ship with Windows (or
// are commonly added). A restored system boots on a different controller
// only if its driver starts at boot; Windows disables the ones it did not
// need during setup.
var bootStorageDrivers = []string{
	"storahci", "stornvme", "msahci", "pciide", "intelide", "atapi", "iaStorV", "iaStorAVC", "iaStorAC", "iaStorA",
	"LSI_SAS", "LSI_SAS2i", "LSI_SAS3i", "LSI_SSS", "megasas", "megasas2i", "megasas35i", "percsas2i", "percsas3i",
	"SmartPqi", "arcsas", "ADP80XX", "HpSAMD", "storvsc", "pvscsi", "vioscsi", "viostor", "VMSCSI",
}
