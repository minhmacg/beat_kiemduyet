use v5.40;
use IO::Uncompress::Unzip qw(unzip $UnzipError);
use JSON;
use Encode qw(encode decode);
use Data::Dumper;
use POSIX qw(strftime);
use utf8;
binmode STDERR, ":encoding(UTF-8)";

if (scalar @ARGV != 2) {die "usage: $0 <zipfile> <outputtsv>"};

my $z = IO::Uncompress::Unzip->new($ARGV[0]) or die $UnzipError;

my %pagename = (
    '1gkdfbchuyencuahanoi' => 'FB - Chuyện của Hà Nội',
    'antoanthxsmacheckbaiquangcao' => ' Quảng Cáo',
    'chotchanbeatnetwork' => 'FB - Beat Network',
    'chotchanpolicybranding' => 'Branding',
    'chotchanshowbeat1g' => 'FB - SHOWBEAT',
    'chottiktokbeatz' => 'TT - HÀNH TINH BEATZ',
    'finaltiktokbeatvn2026' => 'TT - BEATVN',
    'kdbeatnow' => 'FP - BEAT NOW',
    'kdfbbeatthegame' => 'FB - BEAT THE GAME',
    'kdfbbeatvnfinal' => 'FB - Beatvn',
    'kdfbbeatvnlocal' => 'Beatvn Local',
    'kdfbcaothu' => 'FB - Cao thủ',
    'kdfbnghemoi' => 'FB - Nghề Mới',
    'kdhelocal' => 'Beatvn Local',
    'kdhongtotheheart' => 'TT - HÓNG TO THE HEART',
    'kdkienkhongngu' => 'FB - Kiến Không Ngủ',
    'kdkienkhongngutrending' => 'FB - Kiến Không Ngủ Trending',
    'kdpagebeatvn' => 'FB - Beatvn',
    'kdpagehellovietnam' => 'FB - Hello Vietnam',
    'kdsaigonnghenn' => 'FB - Sài Gòn Nghenn',
    'kdtiktokcchn' => 'TT - CCHN',
    'kdtiktokhelocal' => 'TT - Local',
    'kdtiktokshowbeat' => 'TT - SHOWBEAT',
    'kdttbeat_thegame' => 'TT - BEAT THE GAME',
    'kiemduyet_tiktokhellovietnam' => 'TT - HELLO VIETNAM',
    'kiemduyetbeatviralworld' => 'TT - BEAT VIRAL WORLD',
    'kiemduyethongtotheheart' => 'TT - HÓNG TO THE HEART',
    'kiemduyetinsidethebox' => 'FB - Inside The Box',
    'sanphamxkiemduyet' => 'Quảng Cáo',
);
my %kdperpage = (
	'1gkdfbchuyencuahanoi' => "Vũ",
	antoanthxsmacheckbaiquangcao => "Dũng",
	chotchanbeatnetwork => "Vũ",
	chotchanshowbeat1g => "Dũng",
	chottiktokhtbz => "Hưng",
	finaltiktokbeatvn2025 => "Dũng",
	kdbeatnow => "Hưng",
	kdfbbeatvnfinal => "Dũng",
	kdfbcaothu => "Hưng",
	kdfbsaigonnghenn => "Dương",
	kdkienkhongngu => "Dương",
	kdkienkhongngutrending => "Hưng",
	kdtiktokcchn => "Hưng",
	kdtiktokshowbeat => "Vũ",
	kdttbeat_thegame => "Hưng",
	kiemduyetbeatviralworld => "Hưng",
	kiemduyetinsidethebox => "Vũ",
	kiemduyettthellovietnam => "Dương",
	kiemduyettthongheart => "Hưng",
	sanphamxkiemduyet => "Dũng"
);


sub media ($list) {
    return '' unless $list;
    '"' . join('', map { s{.*/}{}r . "\n" } map { $_->{uri} } @$list) . '"';
}

sub progress ($done, $total, $width = 30) {
    return unless $total;
    my $fill = int($width * $done / $total);
    printf STDERR "\r[%s%s] %3d%% %d/%d",
        '#' x $fill, '-' x ($width - $fill),
        100 * $done / $total, $done, $total;
    print STDERR "\n" if $done == $total;
}

sub process ($json, $page, $out) {
    my @msgs = @{ $json->{messages} };
    my %state;

    for my $m (@msgs) {
        # clean content
        my $share_link = $m->{share} ? $m->{share}{link} // '' : '';
        $m->{content} = '' if $m->{content} && $m->{content} eq $share_link;
        if (length($m->{content} // '')) {
            $m->{content} =~ tr/\n\t\r/ /;
            $m->{content} = qq("$m->{content}");
        }

        # reset posting after 30s gap
        my $s = $state{ $m->{sender_name} } //= {};
        $s->{posting} = 0
            if $s->{posting} && $s->{start} - $m->{timestamp_ms} > 30000;

        next unless $m->{reactions};
        for (@{ $m->{reactions} }) {
            $m->{kdv} = $_->{actor} if $_->{reaction} eq "👍";
        }

        # new post: this msg is anchor
        if (!$s->{posting}) {
            @$s{qw(posting start anchor)} = (1, $m->{timestamp_ms}, $m);
            next;
        }

        # same post: merge into anchor
        my $a = $s->{anchor};
        my $eaten = 0;
        if (!$a->{content} && $m->{content}) { $a->{content} = $m->{content}; $eaten = 1 }
        if (!$a->{share}   && $m->{share})   { $a->{share}   = $m->{share};   $eaten = 1 }
        for my $k (qw(photos videos)) {
            next unless $m->{$k};
            push @{ $a->{$k} }, @{ $m->{$k} };
            $eaten = 1;
        }
        $m->{consumed} = 1 if $eaten;
    }

    for my $m (reverse grep { !$_->{consumed} } @msgs) {
        say $out join "\t", map { $_ // '' }
            strftime("%d/%m/%y", localtime($m->{timestamp_ms} / 1000)),
            $page,
            $m->{sender_name},
            $m->{content},
            media($m->{photos}),
            media($m->{videos}),
            $m->{share} ? $m->{share}{link} : undef,
            $m->{kdv},
            $m->{reactions} ? 1 : '';
    }
}

my %pages;
open my $out, ">:encoding(UTF-8)", $ARGV[1];
for (my $s = 1; $s > 0; $s = $z->nextStream) {
    my $name = $z->getHeaderInfo->{Name};
    if ($name =~ /your_facebook_activity\/messages\/inbox\/([^\/]*)\/message_1.json/)
    {
        my $a = ($1 =~ s/_\d+//gr);
        if (exists $pagename{$a})
        {
            $pages{$a}++;
            say STDERR "$a | $pagename{$a}";

            my $buff = do {local $/; <$z>};
            $buff =~ s/\\u00([0-9a-f]{2})/chr(hex($1))/ge;
            #$json_text =~ s/\\x5cu([0-9a-f]{4})/pack("C", hex($1) & 0xff)/ige;
            my $json = decode_json($buff);
            process($json, $pagename{$a}, $out);
        };
    };
}
