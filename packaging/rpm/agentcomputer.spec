%global debug_package %{nil}
%global __strip /bin/true
%global __brp_strip_static_archive /bin/true
%global __brp_strip_comment_note /bin/true
%global _build_id_links none

Name:           agentcomputer
Version:        %{agentcomputer_version}
Release:        %{agentcomputer_release}%{?dist}
Summary:        MCP execution service for AI agents
License:        Apache-2.0
Packager:       %{agentcomputer_packager}
ExclusiveArch:  x86_64
Source0:        agentcomputer-%{version}-linux-amd64.tar.gz
Source1:        agentcomputer-preinstall.sh
Source2:        agentcomputer-postinstall.sh

BuildRequires:  systemd-rpm-macros
Requires:       systemd
Requires:       logrotate
Requires:       /usr/sbin/runuser
Requires(pre):  /usr/bin/getent
Requires(pre):  /usr/bin/grep
Requires(pre):  /usr/bin/systemctl
Requires(pre):  /usr/sbin/groupadd
Requires(pre):  /usr/sbin/useradd
Requires(pre):  /usr/bin/stat
Requires(post): /usr/bin/getent
Requires(post): /usr/bin/stat
Requires(post): /usr/bin/chown
Requires(post): /usr/bin/chmod
Requires(post): /usr/bin/mkdir
Requires(post): /usr/bin/readlink
Requires(post): /usr/bin/systemctl
Requires(preun): /usr/bin/systemctl
Requires(postun): /usr/bin/systemctl
Suggests:       bubblewrap >= 0.6.0
Suggests:       sudo

%description
Agent Computer provides authenticated MCP and REST execution services.
A container runtime is required for docker mode.

%prep
%setup -q -n agentcomputer-%{version}

%build

%install
install -D -m 0755 agentcomputer %{buildroot}%{_bindir}/agentcomputer
install -D -m 0755 confine %{buildroot}%{_libexecdir}/agentcomputer/confine
install -D -m 0755 confine-helper %{buildroot}%{_libexecdir}/agentcomputer/confine-helper
install -D -m 0644 agentcomputer.service %{buildroot}%{_unitdir}/agentcomputer.service
install -D -m 0644 agentcomputer.logrotate %{buildroot}%{_sysconfdir}/logrotate.d/agentcomputer

%pre -f %{SOURCE1}

%post -f %{SOURCE2}

%preun
%systemd_preun agentcomputer.service

%postun
%systemd_postun_with_restart agentcomputer.service

%files
%license LICENSE
%doc INSTALL copyright
%{_bindir}/agentcomputer
%dir %{_libexecdir}/agentcomputer
%{_libexecdir}/agentcomputer/confine
%{_libexecdir}/agentcomputer/confine-helper
%{_unitdir}/agentcomputer.service
%config(noreplace) %{_sysconfdir}/logrotate.d/agentcomputer
