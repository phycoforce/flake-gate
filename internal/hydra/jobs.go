package hydra

import (
	"regexp"
	"strings"
)

// languageSets maps the store-name prefix a package set gives its packages to
// the attribute path of that set.
var languageSets = []struct {
	prefix   *regexp.Regexp
	set      string // ${1} and ${2} come from the prefix
	noDashes bool   // the set leaves the dashes out
	programs bool   // programs in the language are named like this too, and are top-level
}{
	{prefix: regexp.MustCompile(`^python(\d+)\.(\d+)-`), set: "python${1}${2}Packages", programs: true},
	{prefix: regexp.MustCompile(`^perl5[\d.]*-`), set: "perlPackages", noDashes: true, programs: true},
	{prefix: regexp.MustCompile(`^ruby(\d+)\.(\d+)-`), set: "rubyPackages_${1}_${2}", programs: true},
	{prefix: regexp.MustCompile(`^ocaml[\d.]+-`), set: "ocamlPackages", programs: true},
	{prefix: regexp.MustCompile(`^luajit[\d.]+-`), set: "luajitPackages"},
	{prefix: regexp.MustCompile(`^lua(\d+)\.(\d+)-`), set: "lua${1}${2}Packages"},
	{prefix: regexp.MustCompile(`^vimplugin-(?:lua(?:jit)?[\d.]+-)?`), set: "vimPlugins"},
	{prefix: regexp.MustCompile(`^gnome-shell-extension-`), set: "gnomeExtensions"},
}

var majorVersion = regexp.MustCompile(`^-(\d+)`)

// attrsOf lists the attribute paths a package can have in nixpkgs, likeliest
// first. name is pname with the version. A wrong guess costs a request and
// nothing else: a build only counts if it made the exact output.
func attrsOf(pname, name string) []string {
	major := majorVersion.FindStringSubmatch(strings.TrimPrefix(name, pname))
	pname = strings.TrimSuffix(pname, "-unstable")
	for _, l := range languageSets {
		m := l.prefix.FindStringSubmatchIndex(pname)
		if m == nil || m[1] == len(pname) {
			continue
		}
		// A dot would start another level of the path.
		rest := strings.ReplaceAll(strings.TrimSuffix(pname[m[1]:], "-scm"), ".", "-")
		attr := rest
		if l.noDashes {
			attr = strings.ReplaceAll(rest, "-", "")
		}
		attrs := []string{string(l.prefix.ExpandString(nil, l.set, pname, m)) + "." + attr}
		if l.programs {
			attrs = append(attrs, rest)
		}
		return attrs
	}
	if strings.Contains(pname, ".") {
		return []string{strings.ReplaceAll(pname, ".", "-")}
	}
	attrs := []string{pname}
	if strings.HasPrefix(pname, "gst") {
		attrs = append(attrs, "gst_all_1."+pname)
	}
	if strings.HasPrefix(pname, "tree-sitter-") {
		attrs = append(attrs, "tree-sitter-grammars."+pname)
	}
	// Nothing in the name tells these apart.
	attrs = append(attrs, "kdePackages."+pname, "haskellPackages."+pname, "libsForQt5."+pname)
	if u := strings.ReplaceAll(pname, "-", "_"); u != pname {
		attrs = append(attrs, u)
	}
	if major != nil {
		attrs = append(attrs, pname+"_"+major[1])
	}
	return attrs
}
