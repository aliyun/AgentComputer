Name:           chrome-font-shim
Version:        1.0
Release:        1
Summary:        Provides liberation-fonts for google-chrome-stable on Alibaba Cloud Linux 4
License:        MIT
BuildArch:      noarch
Provides:       liberation-fonts = 2.1.5
Requires:       liberation-sans-fonts
Requires:       liberation-fonts-common

%description
Alibaba Cloud Linux 4 ships liberation-sans-fonts but no liberation-fonts
metapackage, which the Google Chrome RPM depends on. This empty package
satisfies that dependency with the fonts the distribution does provide.

%files
