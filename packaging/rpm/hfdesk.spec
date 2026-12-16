# HFDesk - HuggingFace Model Downloader
# RPM Spec for Linux desktop integration
#
# Build:
#   rpmbuild -ba hfdesk.spec \
#     --define "_sourcedir $(pwd)" \
#     --define "_rpmdir $(pwd)/RPMS"
#
# Requires the following files in _sourcedir:
#   hfdesk_linux_amd64  — pre-built binary (Source0)
#   hfdesk.desktop      — Freedesktop entry (Source1)
#   hfdesk.svg          — scalable icon (Source2)
#   LICENSE             — Apache-2.0 license (Source3)
#   README.md           — project readme (Source4)
#
# With --define 'with_xet_helper 1' it also requires and packages the native
# Xet helper:
#   hfdesk-xet_linux_amd64 — helper binary (Source5)

%global appname hfdesk
%global appdesc HuggingFace Model Downloader
%{!?appversion:%global appversion 1.2.1}
# The native Xet helper is an optional payload: release builds stage it and
# pass --define 'with_xet_helper 1', while validation builds without Rust leave
# it out and the package stays HTTP-only.
%{!?with_xet_helper:%global with_xet_helper 0}
# This package repackages a prebuilt, stripped (-s -w) binary: there is no
# debug info to split, and an empty debugfiles.list fails on current rpm.
%global debug_package %{nil}

Name:           %{appname}
Version:        %{?hfdesk_rpm_version}%{!?hfdesk_rpm_version:%{appversion}}
Release:        1%{?dist}
Summary:        Desktop-style web UI for HuggingFace model downloads

License:        Apache-2.0
URL:            https://github.com/bashrusakh/hfdesk
Source0:        hfdesk_linux_amd64
Source1:        hfdesk.desktop
Source2:        hfdesk.svg
Source3:        LICENSE
Source4:        README.md
%if %{with_xet_helper}
Source5:        hfdesk-xet_linux_amd64
%endif

BuildArch:      x86_64
BuildRoot:      %{_tmppath}/%{name}-%{version}-%{release}-root

Requires:       ca-certificates

%description
HFDesk is a local web dashboard for searching, analyzing, downloading, and
managing HuggingFace models and datasets. It runs as a small Go HTTP server
with an embedded web UI and supports resumable downloads, HF cache layout,
LM Studio-style local folders, job tracking, cache browsing, and mirror
operations.

%prep
%setup -q -T -c %{name}-%{version}
cp %{SOURCE0} .
cp %{SOURCE1} .
cp %{SOURCE2} .
cp %{SOURCE3} .
cp %{SOURCE4} .
%if %{with_xet_helper}
cp %{SOURCE5} .
%endif

%build
# Binary is pre-built; nothing to compile.

%install
rm -rf %{buildroot}

# Binary
install -D -m 0755 hfdesk_linux_amd64 %{buildroot}%{_bindir}/hfdesk

# Native Xet helper: same directory as hfdesk, which is the only place
# HFDesk discovers it (it never searches PATH).
%if %{with_xet_helper}
install -D -m 0755 hfdesk-xet_linux_amd64 %{buildroot}%{_bindir}/hfdesk-xet
%endif

# Desktop file
install -D -m 0644 hfdesk.desktop %{buildroot}%{_datadir}/applications/hfdesk.desktop

# Icon (scalable SVG)
install -D -m 0644 hfdesk.svg %{buildroot}%{_datadir}/icons/hicolor/scalable/apps/hfdesk.svg

%clean
rm -rf %{buildroot}

%files
%defattr(-,root,root,-)
%{_bindir}/hfdesk
%if %{with_xet_helper}
%{_bindir}/hfdesk-xet
%endif
%{_datadir}/applications/hfdesk.desktop
%{_datadir}/icons/hicolor/scalable/apps/hfdesk.svg

%license LICENSE
%doc README.md

%changelog
* Mon Jun 29 2026 HFDesk Maintainer <https://github.com/bashrusakh/hfdesk> - 1.2.1-1
- Initial RPM package with desktop integration
