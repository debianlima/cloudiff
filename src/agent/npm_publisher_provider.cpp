#include "cloudiff/npm_publisher_provider.hpp"
#include <boost/asio.hpp>
#include <boost/beast.hpp>
#include <openssl/pem.h>
#include <openssl/x509v3.h>
#include <algorithm>
#include <chrono>
#include <cctype>
#include <cstdlib>
#include <fcntl.h>
#include <fstream>
#include <iomanip>
#include <set>
#include <sstream>
#include <stdexcept>
#include <sys/file.h>
#include <sys/wait.h>
#include <thread>
#include <signal.h>
#include <unistd.h>

namespace cloudiff {
namespace asio = boost::asio;
namespace beast = boost::beast;
namespace http = beast::http;
using tcp = asio::ip::tcp;

namespace {
class ValidationError final : public std::runtime_error { using std::runtime_error::runtime_error; };
std::string env_or(const char* name,std::string fallback={}){const char* v=std::getenv(name);return v?std::string(v):std::move(fallback);}
bool env_bool(const char* name,bool fallback){auto v=env_or(name);if(v.empty())return fallback;std::transform(v.begin(),v.end(),v.begin(),[](unsigned char c){return static_cast<char>(std::tolower(c));});return v=="1"||v=="true"||v=="yes"||v=="on";}
int env_int(const char* name,int fallback){try{return std::stoi(env_or(name,std::to_string(fallback)));}catch(...){return fallback;}}
std::string now_utc(){const auto now=std::chrono::system_clock::now();const auto tt=std::chrono::system_clock::to_time_t(now);std::tm tm{};gmtime_r(&tt,&tm);std::ostringstream o;o<<std::put_time(&tm,"%Y-%m-%dT%H:%M:%SZ");return o.str();}
bool constant_time_equal(std::string_view a,std::string_view b){unsigned char diff=static_cast<unsigned char>(a.size()^b.size());const auto n=std::max(a.size(),b.size());for(std::size_t i=0;i<n;++i){const unsigned char x=i<a.size()?static_cast<unsigned char>(a[i]):0;const unsigned char y=i<b.size()?static_cast<unsigned char>(b[i]):0;diff=static_cast<unsigned char>(diff|(x^y));}return diff==0;}
bool valid_label(std::string_view s){if(s.empty()||s.size()>63||s.front()=='-'||s.back()=='-')return false;return std::all_of(s.begin(),s.end(),[](unsigned char c){return std::islower(c)||std::isdigit(c)||c=='-';});}
bool safe_dns_name(const std::string& name){
    if(name.empty()||name.size()>253)return false;
    std::size_t start=0;
    while(start<name.size()){
        const auto dot=name.find('.',start);const auto end=dot==std::string::npos?name.size():dot;
        if(!valid_label(std::string_view(name).substr(start,end-start)))return false;
        if(dot==std::string::npos)break;start=dot+1;
    }
    return name.ends_with(".cloudiff.duckdns.org");
}
bool safe_cert(std::string_view s){return !s.empty()&&s.size()<=200&&std::all_of(s.begin(),s.end(),[](unsigned char c){return std::isalnum(c)||c=='-'||c=='_'||c=='.';});}
long long as_int(const nlohmann::json& value,const char* field){try{if(value.is_number_integer())return value.get<long long>();if(value.is_string()){std::size_t used=0;auto s=value.get<std::string>();auto v=std::stoll(s,&used);if(used==s.size())return v;}}catch(...){}throw ValidationError(std::string("invalid_")+field);}
void validate_num(long long num,long long maximum,const char* field){if(num<1||num>maximum)throw ValidationError(std::string("invalid_")+field);}
void ensure_maps(nlohmann::json& state){if(!state.is_object())state=nlohmann::json::object();for(const char* k:{"projects","aliases","stages","tenants"})if(!state.contains(k)||!state[k].is_object())state[k]=nlohmann::json::object();if(!state.contains("domains")||!state["domains"].is_object())state["domains"]=nlohmann::json::object();}

constexpr const char* kPublisherRuntimeUpstream="http://10.62.91.26:18150";
constexpr const char* kPublisherTenantUpstream="http://10.62.91.27:8099";
constexpr const char* kPublisherWildcardCert="cloudiff-wildcard";

std::set<std::string> managed_server_names(const std::string& text){
    std::set<std::string> names;
    std::size_t pos=0;
    while((pos=text.find("server_name ",pos))!=std::string::npos){
        pos+=12;
        const auto semi=text.find(';',pos);
        if(semi==std::string::npos)break;
        std::string name=text.substr(pos,semi-pos);
        while(!name.empty()&&(name.back()==' '||name.back()=='\t'||name.back()=='\r'))name.pop_back();
        if(!name.empty())names.insert(name);
        pos=semi+1;
    }
    return names;
}

void run_command(const std::vector<std::string>& command,int timeout_seconds){
    if(command.empty())throw std::runtime_error("command_empty");
    pid_t pid=fork();
    if(pid<0)throw std::runtime_error("fork_failed");
    if(pid==0){
        std::vector<char*> argv;argv.reserve(command.size()+1);
        for(const auto& part:command)argv.push_back(const_cast<char*>(part.c_str()));
        argv.push_back(nullptr);execvp(argv[0],argv.data());_exit(127);
    }
    const auto deadline=std::chrono::steady_clock::now()+std::chrono::seconds(std::max(1,timeout_seconds));
    int status=0;
    for(;;){
        const pid_t r=waitpid(pid,&status,WNOHANG);
        if(r==pid)break;
        if(r<0)throw std::runtime_error("waitpid_failed");
        if(std::chrono::steady_clock::now()>=deadline){kill(pid,SIGKILL);(void)waitpid(pid,&status,0);throw std::runtime_error("command_timeout:"+command.front());}
        std::this_thread::sleep_for(std::chrono::milliseconds(20));
    }
    if(!WIFEXITED(status)||WEXITSTATUS(status)!=0)throw std::runtime_error("command_failed:"+command.front()+":"+std::to_string(WIFEXITED(status)?WEXITSTATUS(status):-1));
}
bool certificate_covers(const std::filesystem::path& cert,const std::vector<std::string>& domains){
    FILE* file=fopen(cert.c_str(),"r");if(!file)return false;
    X509* x=PEM_read_X509(file,nullptr,nullptr,nullptr);fclose(file);if(!x)return false;
    bool ok=true;for(const auto& domain:domains){if(X509_check_host(x,domain.c_str(),domain.size(),0,nullptr)!=1){ok=false;break;}}
    X509_free(x);return ok;
}
std::string error_detail(const std::exception& e){std::string s=e.what();if(s.size()>500)s.resize(500);return s;}

class FileLock final {
    int fd_{-1};
public:
    explicit FileLock(const std::filesystem::path& path){
        fd_=::open(path.c_str(),O_CREAT|O_RDWR|O_CLOEXEC,0600);
        if(fd_<0)throw std::runtime_error("publisher_lock_open_failed");
        if(::flock(fd_,LOCK_EX)!=0){::close(fd_);fd_=-1;throw std::runtime_error("publisher_lock_failed");}
    }
    ~FileLock(){if(fd_>=0){::flock(fd_,LOCK_UN);::close(fd_);}}
    FileLock(const FileLock&)=delete;FileLock& operator=(const FileLock&)=delete;
};

bool valid_template(const std::string& t){
    return t=="tenant"||t=="project"||t=="version"||t=="stage"||t=="branch"||t=="alias_stable"||t=="alias_version";
}
std::string default_role_for_template(const std::string& t){
    if(t=="tenant")return "tenant";
    if(t=="project"||t=="version")return "P";
    if(t=="stage"||t=="branch")return "W";
    if(t=="alias_stable"||t=="alias_version")return "alias";
    return "";
}
bool valid_middleware(const std::string& m){
    return m=="hsts"||m=="nosniff"||m=="frame_ancestors"||m=="tenant_referrer"||m=="tenant_csp"||m=="hide_proxy_headers"||m=="alias_prefix";
}

struct VhostSpec final {
    std::string host;
    std::string template_name;
    std::string role;
    std::string cert;
    std::string upstream;
    std::string host_header{"$host"};
    bool tenant{false};
    bool hide_proxy_headers{false};
    bool alias_stable{false};
    bool redirect_https{true};
    bool tls{true};
    bool has_middleware_override{false};
    std::set<std::string> middlewares;
    bool from_legacy{false};
};

std::set<std::string> default_middlewares(const VhostSpec& s){
    std::set<std::string> m;
    if(s.tenant){m.insert("hsts");m.insert("nosniff");m.insert("tenant_referrer");m.insert("tenant_csp");}
    else{m.insert("hsts");m.insert("nosniff");m.insert("frame_ancestors");}
    if(s.hide_proxy_headers)m.insert("hide_proxy_headers");
    if(s.alias_stable)m.insert("alias_prefix");
    return m;
}

std::vector<VhostSpec> legacy_specs(const nlohmann::json& state){
    std::vector<VhostSpec> specs;
    auto add=[&](const std::string& host,const std::string& tpl,const std::string& role,const std::string& cert,const std::string& upstream,const std::string& host_header,bool tenant,bool hide,bool alias_stable){
        VhostSpec s;s.host=host;s.template_name=tpl;s.role=role;s.cert=cert;s.upstream=upstream;s.host_header=host_header;
        s.tenant=tenant;s.hide_proxy_headers=hide;s.alias_stable=alias_stable;s.from_legacy=true;specs.push_back(std::move(s));
    };
    const auto tenants=state.value("tenants",nlohmann::json::object());
    for(auto it=tenants.begin();it!=tenants.end();++it){if(it.key()=="aluno")continue;add(it.key()+".cloudiff.duckdns.org","tenant","tenant",it.value().value("cert",""),kPublisherTenantUpstream,"$host",true,false,false);}
    const auto projects=state.value("projects",nlohmann::json::object());
    std::vector<std::pair<int,std::string>> pkeys;
    for(auto it=projects.begin();it!=projects.end();++it){try{pkeys.emplace_back(std::stoi(it.key()),it.key());}catch(...){throw ValidationError("invalid_project_state");}}
    std::sort(pkeys.begin(),pkeys.end());
    for(const auto& [num,key]:pkeys){
        const auto& p=projects.at(key);const int active=p.value("active_deploy",0);const std::string scert=p.value("stable_cert","");
        if(active>0&&!scert.empty())add(std::to_string(num)+".cloudiff.duckdns.org","project","P",scert,kPublisherRuntimeUpstream,"$host",false,false,false);
        const auto versions=p.value("versions",nlohmann::json::object());
        std::vector<int> deps;for(auto it=versions.begin();it!=versions.end();++it)deps.push_back(std::stoi(it.key()));
        std::sort(deps.begin(),deps.end());
        for(int dep:deps)add(std::to_string(num)+"-d"+std::to_string(dep)+".cloudiff.duckdns.org","version","P",versions.at(std::to_string(dep)).value("cert",""),kPublisherRuntimeUpstream,"$host",false,false,false);
    }
    const auto stages=state.value("stages",nlohmann::json::object());
    for(auto it=stages.begin();it!=stages.end();++it){
        const std::string st=it.value().value("stage","");const std::string role=st=="homologation"?"H":(st=="publication"?"P":"W");
        add(it.key()+".cloudiff.duckdns.org","stage",role,it.value().value("cert",""),kPublisherRuntimeUpstream,"$host",false,true,false);
    }
    const auto aliases=state.value("aliases",nlohmann::json::object());
    for(auto it=aliases.begin();it!=aliases.end();++it){
        const auto& a=it.value();const int num=a.value("public_number",0);const int active=a.value("active_deploy",0);
        add(it.key()+".cloudiff.duckdns.org","alias_stable","alias",a.value("cert",""),kPublisherRuntimeUpstream,std::to_string(num)+".cloudiff.duckdns.org",false,false,true);
        auto versions=a.value("versions",nlohmann::json::object());
        if(versions.empty()&&a.contains("version_cert")&&active>0)versions[std::to_string(active)]={{"cert",a.value("version_cert","")}};
        std::vector<int> deps;for(auto v=versions.begin();v!=versions.end();++v)deps.push_back(std::stoi(v.key()));
        std::sort(deps.begin(),deps.end());
        for(int dep:deps)add(std::to_string(dep)+"."+it.key()+".cloudiff.duckdns.org","alias_version","alias",versions.at(std::to_string(dep)).value("cert",""),kPublisherRuntimeUpstream,std::to_string(num)+"-d"+std::to_string(dep)+".cloudiff.duckdns.org",false,false,false);
    }
    return specs;
}

std::vector<VhostSpec> build_specs(const nlohmann::json& state,std::set<std::string>& disabled_hosts){
    auto specs=legacy_specs(state);
    std::set<std::string> known;for(const auto& s:specs)known.insert(s.host);
    const auto domains=state.contains("domains")&&state["domains"].is_object()?state["domains"]:nlohmann::json::object();
    for(auto it=domains.begin();it!=domains.end();++it){
        const std::string host=it.key();const auto& e=it.value();
        if(!safe_dns_name(host)||!e.is_object())continue;
        if(e.contains("enabled")&&e["enabled"].is_boolean()&&!e["enabled"].get<bool>()){disabled_hosts.insert(host);continue;}
        if(known.count(host))continue;
        if(!e.contains("template")||!e["template"].is_string()||!valid_template(e["template"].get<std::string>()))continue;
        const std::string tpl=e["template"].get<std::string>();
        VhostSpec s;s.host=host;s.template_name=tpl;s.role=e.value("role",default_role_for_template(tpl));
        s.cert=e.value("cert",std::string(kPublisherWildcardCert));
        s.tenant=(tpl=="tenant");
        s.upstream=s.tenant?kPublisherTenantUpstream:kPublisherRuntimeUpstream;
        s.host_header="$host";
        s.hide_proxy_headers=(tpl=="stage"||tpl=="branch");
        s.alias_stable=(tpl=="alias_stable");
        s.from_legacy=false;
        specs.push_back(std::move(s));
    }
    std::vector<VhostSpec> out;
    for(auto& s:specs){
        if(disabled_hosts.count(s.host))continue;
        if(domains.contains(s.host)&&domains[s.host].is_object()){
            const auto& e=domains.at(s.host);
            if(e.contains("cert")&&e["cert"].is_string()&&!e["cert"].get<std::string>().empty())s.cert=e["cert"].get<std::string>();
            if(e.contains("cert_mode")&&e["cert_mode"].is_string()){
                if(e["cert_mode"]=="none")s.tls=false;
                else if(e["cert_mode"]!="named")throw ValidationError("invalid_cert_mode");
            }
            if(e.contains("redirect_https")&&e["redirect_https"].is_boolean())s.redirect_https=e["redirect_https"].get<bool>();
            if(e.contains("middlewares")){
                if(!e["middlewares"].is_array())throw ValidationError("invalid_middlewares");
                std::set<std::string> m;
                for(const auto& x:e["middlewares"]){if(!x.is_string()||!valid_middleware(x.get<std::string>()))throw ValidationError("invalid_middleware");m.insert(x.get<std::string>());}
                s.middlewares=m;s.has_middleware_override=true;
            }
            if(e.contains("host_header")&&e["host_header"].is_string()&&!e["host_header"].get<std::string>().empty()){
                const std::string h=e["host_header"].get<std::string>();
                if(h!="$host"&&!safe_dns_name(h))throw ValidationError("invalid_host_header");
                s.host_header=h;
            }
            if(e.contains("upstream")&&e["upstream"].is_string()){
                const std::string u=e["upstream"].get<std::string>();
                if(u==kPublisherRuntimeUpstream||u==kPublisherTenantUpstream)s.upstream=u;
                else throw ValidationError("invalid_upstream");
            }
        }
        if(!s.tls&&s.redirect_https)throw ValidationError("redirect_requires_tls");
        if(!s.has_middleware_override)s.middlewares=default_middlewares(s);
        out.push_back(std::move(s));
    }
    return out;
}

void sync_domains_locked(nlohmann::json& state){
    if(!state.contains("domains")||!state["domains"].is_object())state["domains"]=nlohmann::json::object();
    auto& domains=state["domains"];
    for(const auto& s:legacy_specs(state)){
        if(domains.contains(s.host))continue;
        domains[s.host]={{"enabled",true},{"role",s.role},{"template",s.template_name},{"cert",s.cert},{"redirect_https",true},{"updated_at",now_utc()}};
    }
}
} // namespace

NpmPublisherProvider::NpmPublisherProvider(PublisherOptions options):options_(std::move(options)){
    if(options_.token.empty())throw std::invalid_argument("publisher token required");
    if(std::filesystem::exists(options_.state_path)){
        std::ifstream in(options_.state_path); if(!in)throw std::runtime_error("state_open_failed"); in>>state_;
    }else state_=nlohmann::json::object();
    ensure_maps(state_);
}
std::string NpmPublisherProvider::ensure_certificate(const std::string& name,const std::vector<std::string>& requested_domains) const{
    if(!safe_cert(name))throw ValidationError("invalid_certificate_name");
    std::vector<std::string> domains=requested_domains;
    std::sort(domains.begin(),domains.end());domains.erase(std::unique(domains.begin(),domains.end()),domains.end());
    if(domains.empty()||!std::all_of(domains.begin(),domains.end(),safe_dns_name))throw ValidationError("invalid_certificate_domain");
    if(options_.dry_run)return name;
    std::scoped_lock cert_lock(certificate_mutex_);
    const auto cert=options_.certificate_root/name/"fullchain.pem";
    if(std::filesystem::exists(cert)&&certificate_covers(cert,domains))return name;
    if(!options_.acme_enabled)throw std::runtime_error("certificate_missing_or_mismatch_v10:"+name);
    auto command=options_.certbot_command_prefix;
    command.push_back("--cert-name");command.push_back(name);
    for(const auto& domain:domains){command.push_back("-d");command.push_back(domain);}
    command.insert(command.end(),{"--non-interactive","--agree-tos","--register-unsafely-without-email","--keep-until-expiring"});
    if(std::filesystem::exists(cert))command.push_back("--force-renewal");
    run_command(command,300);
    if(!std::filesystem::exists(cert)||!certificate_covers(cert,domains))throw std::runtime_error("certificate_san_mismatch:"+name);
    return name;
}
void NpmPublisherProvider::save_state_locked(){
    std::filesystem::create_directories(options_.state_path.parent_path());
    auto tmp=options_.state_path;tmp+=".tmp";
    {std::ofstream out(tmp,std::ios::trunc);if(!out)throw std::runtime_error("state_write_failed");out<<state_.dump(2)<<'\n';out.flush();if(!out)throw std::runtime_error("state_flush_failed");}
    std::filesystem::permissions(tmp,std::filesystem::perms::owner_read|std::filesystem::perms::owner_write,std::filesystem::perm_options::replace);
    std::filesystem::rename(tmp,options_.state_path);
}

std::string NpmPublisherProvider::render_managed_block(const nlohmann::json& state) const{
    std::set<std::string> disabled_hosts;
    const auto specs=build_specs(state,disabled_hosts);
    std::ostringstream out; out<<"# CloudIF managed publications BEGIN\n";
    auto emit_headers=[&](const VhostSpec& s){
        if(s.middlewares.count("hsts"))out<<"    add_header Strict-Transport-Security \"max-age=31536000; includeSubDomains\" always;\n";
        if(s.middlewares.count("nosniff"))out<<"    add_header X-Content-Type-Options nosniff always;\n";
        if(s.middlewares.count("tenant_referrer"))out<<"    add_header Referrer-Policy strict-origin-when-cross-origin always;\n";
        if(s.middlewares.count("tenant_csp"))out<<"    add_header Content-Security-Policy \"upgrade-insecure-requests; block-all-mixed-content\" always;\n";
        if(s.middlewares.count("frame_ancestors"))out<<"    add_header Content-Security-Policy \"frame-ancestors 'self' https://cloudiff.duckdns.org\" always;\n";
    };
    auto emit_alias_prefixes=[&](const VhostSpec& s){
        if(!s.middlewares.count("alias_prefix"))return;
        for(const char* prefix:{"cloudiff","cloudif"}){
            out<<"    location ^~ /"<<prefix<<"/ {\n        proxy_http_version 1.1;\n        proxy_set_header Host $host;\n        proxy_set_header X-Real-IP $remote_addr;\n        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n        proxy_set_header X-Forwarded-Proto https;\n        proxy_set_header X-Forwarded-Host $host;\n        proxy_set_header Upgrade $http_upgrade;\n        proxy_set_header Connection \"upgrade\";\n        proxy_pass "<<kPublisherTenantUpstream<<";\n    }\n";
        }
    };
    auto emit_proxy=[&](const VhostSpec& s,bool https_scheme){
        out<<"    location / {\n        proxy_http_version 1.1;\n        proxy_set_header Host "<<s.host_header<<";\n"
           <<"        proxy_set_header X-Real-IP $remote_addr;\n        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n"
           <<"        proxy_set_header X-Forwarded-Proto "<<(https_scheme?"https":"http")<<";\n        proxy_set_header X-Forwarded-Host $host;\n"
           <<"        proxy_set_header Upgrade $http_upgrade;\n        proxy_set_header Connection \"upgrade\";\n";
        if(s.middlewares.count("hide_proxy_headers"))out<<"        proxy_hide_header X-Frame-Options;\n        proxy_hide_header Content-Security-Policy;\n";
        out<<"        proxy_pass "<<s.upstream<<";\n    }\n";
    };
    for(const auto& s:specs){
        if(!valid_label(s.host.substr(0,s.host.find('.')))||!safe_cert(s.cert))throw ValidationError("unsafe_render_value");
        out<<"server {\n    listen 80;\n    listen [::]:80;\n    server_name "<<s.host<<";\n"
           <<"    location ^~ /.well-known/acme-challenge/ { root /data/letsencrypt-acme-challenge; default_type text/plain; }\n";
        if(s.tls&&s.redirect_https){
            out<<"    location / { return 301 https://$host$request_uri; }\n";
        }else{
            emit_headers(s);emit_alias_prefixes(s);emit_proxy(s,false);
        }
        out<<"}\n";
        if(s.tls){
            out<<"server {\n    listen 443 ssl;\n    listen [::]:443 ssl;\n    http2 on;\n    server_name "<<s.host<<";\n"
               <<"    ssl_certificate /etc/letsencrypt/live/"<<s.cert<<"/fullchain.pem;\n"
               <<"    ssl_certificate_key /etc/letsencrypt/live/"<<s.cert<<"/privkey.pem;\n"
               <<"    include conf.d/include/ssl-ciphers.conf;\n";
            emit_headers(s);emit_alias_prefixes(s);emit_proxy(s,true);
            out<<"}\n\n";
        }
    }
    out<<"# CloudIF managed publications END\n";return out.str();
}

PublisherRenderOutcome NpmPublisherProvider::render_locked(const std::set<std::string>& allowed_removed_hosts){
    PublisherRenderOutcome outcome;
    const auto managed=render_managed_block(state_);
    std::filesystem::create_directories(options_.nginx_conf_path.parent_path());
    if(options_.dry_run){
        std::string old;
        {std::ifstream in(options_.nginx_conf_path);if(in)old.assign((std::istreambuf_iterator<char>(in)),{});}
        outcome.hosts=managed_server_names(managed).size();
        if(old==managed){outcome.changed=false;return outcome;}
        auto tmp=options_.nginx_conf_path;tmp+=".tmp";
        {std::ofstream out(tmp,std::ios::trunc);if(!out)throw std::runtime_error("nginx_shadow_write_failed");out<<managed;out.flush();if(!out)throw std::runtime_error("nginx_shadow_flush_failed");}
        std::filesystem::permissions(tmp,std::filesystem::perms::owner_read|std::filesystem::perms::owner_write,std::filesystem::perm_options::replace);
        std::filesystem::rename(tmp,options_.nginx_conf_path);
        outcome.changed=true;return outcome;
    }
    std::ifstream in(options_.nginx_conf_path);if(!in)throw std::runtime_error("nginx_live_open_failed");
    const std::string old((std::istreambuf_iterator<char>(in)),{});
    const std::string begin="# CloudIF managed publications BEGIN",end="# CloudIF managed publications END";
    std::string next=old;const auto b=old.find(begin);const auto e=b==std::string::npos?std::string::npos:old.find(end,b);
    std::set<std::string> old_names,new_names;
    if(b!=std::string::npos&&e!=std::string::npos){
        const std::string old_managed=old.substr(b,e+end.size()-b);
        old_names=managed_server_names(old_managed);
        new_names=managed_server_names(managed);
        const auto& domains=state_.contains("domains")&&state_["domains"].is_object()?state_["domains"]:nlohmann::json::object();
        std::string dropped;
        for(const auto& name:old_names){
            if(new_names.count(name)==0&&allowed_removed_hosts.count(name)==0){
                const bool explicitly_disabled=domains.contains(name)&&domains[name].is_object()&&domains[name].contains("enabled")&&domains[name]["enabled"].is_boolean()&&!domains[name]["enabled"].get<bool>();
                if(!explicitly_disabled){if(!dropped.empty())dropped+=",";dropped+=name;}
            }
        }
        if(!dropped.empty())throw ValidationError("render_would_drop_vhosts:"+dropped);
        std::string managed_inline=managed;
        const bool had_newline=e+end.size()<old.size()&&old[e+end.size()]=='\n';
        if(had_newline&&!managed_inline.empty()&&managed_inline.back()=='\n')managed_inline.pop_back();
        next.replace(b,e+end.size()-b,managed_inline);
    }else{
        old_names={};new_names=managed_server_names(managed);
        if(!next.empty()&&next.back()!='\n')next.push_back('\n');next+="\n"+managed+"\n";
    }
    outcome.hosts=new_names.size();
    if(next==old){outcome.changed=false;return outcome;}
    const auto epoch=std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now().time_since_epoch()).count();
    auto backup=options_.nginx_conf_path;backup+=".bkp-v2-canary-"+std::to_string(epoch);
    std::error_code backup_ec;
    std::filesystem::copy_file(options_.nginx_conf_path,backup,std::filesystem::copy_options::overwrite_existing,backup_ec);
    if(backup_ec||!std::filesystem::exists(backup)||std::filesystem::file_size(backup)!=old.size())throw std::runtime_error("nginx_backup_failed");
    std::filesystem::permissions(backup,std::filesystem::perms::owner_read|std::filesystem::perms::owner_write,std::filesystem::perm_options::replace);
    const auto mode=std::filesystem::status(options_.nginx_conf_path).permissions();
    auto tmp=options_.nginx_conf_path;tmp+=".tmp-v2-canary";
    {std::ofstream out(tmp,std::ios::trunc);if(!out)throw std::runtime_error("nginx_live_write_failed");out<<next;out.flush();if(!out)throw std::runtime_error("nginx_live_flush_failed");}
    std::filesystem::permissions(tmp,mode,std::filesystem::perm_options::replace);std::filesystem::rename(tmp,options_.nginx_conf_path);
    try{run_command(options_.nginx_test_command,30);run_command(options_.nginx_reload_command,30);}
    catch(...){std::filesystem::copy_file(backup,options_.nginx_conf_path,std::filesystem::copy_options::overwrite_existing);try{run_command(options_.nginx_reload_command,30);}catch(...){}throw;}
    outcome.changed=true;outcome.backup=backup.filename().string();
    return outcome;
}
nlohmann::json NpmPublisherProvider::state_snapshot() const{std::scoped_lock lock(mutex_);return state_;}
PublisherResponse NpmPublisherProvider::handle(std::string_view method,std::string_view path,std::string_view presented_token,std::string_view body){
    if(method=="GET"&&path=="/health")return {200,{{"ok",true},{"service","cloudif-npm-publisher"}}};
    if(method!="POST")return {404,{{"ok",false},{"error","not_found"}}};
    if(!constant_time_equal(presented_token,options_.token))return {403,{{"ok",false},{"error","forbidden"}}};
    nlohmann::json payload;try{payload=nlohmann::json::parse(body.empty()?"{}":std::string(body));}catch(const std::exception& e){return {422,{{"ok",false},{"error","JSONDecodeError"},{"detail",error_detail(e)}}};}
    if(!payload.is_object())return {422,{{"ok",false},{"error","ValueError"},{"detail","invalid_payload"}}};
    std::scoped_lock lock(mutex_);const auto before=state_;
    try{
        FileLock file_lock(options_.state_path.parent_path()/".publisher.lock");
        std::set<std::string> allowed_removed_hosts;
        bool is_reconcile=false;
        nlohmann::json audit=nlohmann::json::object();
        auto activate_domain=[&](const std::string& host,const std::string& tpl,const std::string& role,const std::string& cert){
            auto& d=state_["domains"][host];if(!d.is_object())d=nlohmann::json::object();
            d["enabled"]=true;d["template"]=tpl;d["role"]=role;if(!cert.empty())d["cert"]=cert;d["updated_at"]=now_utc();d.erase("disabled_at");d.erase("disabled_reason");
        };
        auto apply_intent=[&](nlohmann::json& st,const nlohmann::json& pl,std::set<std::string>& allowed_removed,nlohmann::json& aud){
            if(!st.contains("domains")||!st["domains"].is_object())st["domains"]=nlohmann::json::object();
            auto& domains=st["domains"];
            auto legacy=std::set<std::string>();for(const auto& s:legacy_specs(st))legacy.insert(s.host);
            const std::string reason=pl.contains("reason")&&pl["reason"].is_string()?pl["reason"].get<std::string>():"";
            auto ensure_entry=[&](const std::string& host)->nlohmann::json&{
                if(!safe_dns_name(host))throw ValidationError("invalid_domain_host:"+host);
                auto& d=domains[host];if(!d.is_object())d=nlohmann::json::object();
                if(!legacy.count(host)&&!d.contains("template"))throw ValidationError("unknown_domain_requires_template:"+host);
                return d;
            };
            aud["touched"]=nlohmann::json::array();
            nlohmann::json intent=nlohmann::json::object();
            if(pl.contains("intent")){if(!pl["intent"].is_object())throw ValidationError("invalid_intent");intent=pl["intent"];}
            else if(pl.contains("domains")){if(!pl["domains"].is_object())throw ValidationError("invalid_intent");intent=pl["domains"];}
            for(auto it=intent.begin();it!=intent.end();++it){
                const std::string host=it.key();if(!it.value().is_object())throw ValidationError("invalid_domain_intent");
                if(safe_dns_name(host)&&!legacy.count(host)){
                    auto& pre=domains[host];if(!pre.is_object())pre=nlohmann::json::object();
                    if(!pre.contains("template")&&it.value().contains("template")&&it.value()["template"].is_string())pre["template"]=it.value()["template"];
                }
                auto& d=ensure_entry(host);const auto original=d;const auto& in=it.value();
                for(auto f=in.begin();f!=in.end();++f){
                    const std::string key=f.key();const auto& v=f.value();
                    if(key=="enabled"){if(!v.is_boolean())throw ValidationError("invalid_domain_enabled");d["enabled"]=v;}
                    else if(key=="cert"){if(!v.is_string()||!safe_cert(v.get<std::string>()))throw ValidationError("invalid_domain_cert");d["cert"]=v;}
                    else if(key=="cert_mode"){if(!v.is_string()||(v!="named"&&v!="none"))throw ValidationError("invalid_cert_mode");d["cert_mode"]=v;}
                    else if(key=="redirect_https"){if(!v.is_boolean())throw ValidationError("invalid_redirect_https");d["redirect_https"]=v;}
                    else if(key=="middlewares"){
                        if(!v.is_array())throw ValidationError("invalid_middlewares");
                        std::set<std::string> seen;
                        for(const auto& m:v){if(!m.is_string()||!valid_middleware(m.get<std::string>()))throw ValidationError("invalid_middleware");if(!seen.insert(m.get<std::string>()).second)throw ValidationError("duplicate_middleware");}
                        d["middlewares"]=v;
                    }
                    else if(key=="template"){if(!v.is_string()||!valid_template(v.get<std::string>()))throw ValidationError("invalid_domain_template");const auto t=v.get<std::string>();d["template"]=t;if(!d.contains("role"))d["role"]=default_role_for_template(t);}
                    else if(key=="role"){if(!v.is_string()||v.get<std::string>().empty()||v.get<std::string>().size()>32)throw ValidationError("invalid_domain_role");d["role"]=v;}
                    else if(key=="host_header"){if(!v.is_string())throw ValidationError("invalid_host_header");const auto h=v.get<std::string>();if(h!="$host"&&!safe_dns_name(h))throw ValidationError("invalid_host_header");d["host_header"]=h;}
                    else if(key=="upstream"){if(!v.is_string())throw ValidationError("invalid_upstream");const auto u=v.get<std::string>();if(u!=kPublisherRuntimeUpstream&&u!=kPublisherTenantUpstream)throw ValidationError("invalid_upstream");d["upstream"]=u;}
                    else if(key=="reason"){if(!v.is_string())throw ValidationError("invalid_reason");d["disabled_reason"]=v;}
                    else throw ValidationError("invalid_intent_field:"+key);
                }
                if(d.contains("enabled")&&d["enabled"].is_boolean()&&!d["enabled"].get<bool>()){
                    if(!d.contains("disabled_at"))d["disabled_at"]=now_utc();
                    if(!d.contains("disabled_reason")&&!reason.empty())d["disabled_reason"]=reason;
                }else{
                    d.erase("disabled_at");d.erase("disabled_reason");
                    if(!d.contains("enabled"))d["enabled"]=true;
                }
                if(d.dump()!=original.dump())d["updated_at"]=now_utc();
                aud["touched"].push_back(host);
            }
            auto mark=[&](const std::string& host,bool on,const std::string& why){
                auto& d=ensure_entry(host);const auto original=d;
                d["enabled"]=on;
                if(on){d.erase("disabled_at");d.erase("disabled_reason");}
                else{if(!d.contains("disabled_at"))d["disabled_at"]=now_utc();if(!why.empty())d["disabled_reason"]=why;}
                if(d.dump()!=original.dump())d["updated_at"]=now_utc();
                aud["touched"].push_back(host);
            };
            if(pl.contains("enabled")){if(!pl["enabled"].is_array())throw ValidationError("invalid_enabled_list");for(const auto& x:pl["enabled"]){if(!x.is_string())throw ValidationError("invalid_domain_host");mark(x.get<std::string>(),true,"");}}
            if(pl.contains("disabled")){
                if(!pl["disabled"].is_array())throw ValidationError("invalid_disabled_list");
                for(const auto& x:pl["disabled"]){
                    std::string host,why=reason;
                    if(x.is_string())host=x.get<std::string>();
                    else if(x.is_object()&&x.contains("host")&&x["host"].is_string()){host=x["host"].get<std::string>();if(x.contains("reason")&&x["reason"].is_string())why=x["reason"].get<std::string>();}
                    else throw ValidationError("invalid_disabled_list");
                    mark(host,false,why);
                }
            }
            if(pl.contains("remove")){
                if(!pl["remove"].is_array())throw ValidationError("invalid_remove_list");
                for(const auto& x:pl["remove"]){
                    if(!x.is_string())throw ValidationError("invalid_domain_host");
                    const std::string host=x.get<std::string>();if(!safe_dns_name(host))throw ValidationError("invalid_domain_host:"+host);
                    if(legacy.count(host))throw ValidationError("remove_requires_unpublish_or_tenant_delete:"+host);
                    allowed_removed.insert(host);domains.erase(host);
                    aud["touched"].push_back(host);
                }
            }
        };
        auto version=[&](long long num,long long dep){validate_num(num,999999999,"number");validate_num(dep,999999,"number");auto key=std::to_string(num),dkey=std::to_string(dep);auto& p=state_["projects"][key];if(!p.is_object())p={{"active_deploy",0},{"versions",nlohmann::json::object()}};if(!p.contains("versions")||!p["versions"].is_object())p["versions"]=nlohmann::json::object();std::string cert;if(p["versions"].contains(dkey)&&p["versions"][dkey].is_object())cert=p["versions"][dkey].value("cert","");if(cert.empty())cert=ensure_certificate("cloudif-p"+key+"-d"+dkey,{key+"-d"+dkey+".cloudiff.duckdns.org"});p["versions"][dkey]={{"cert",cert},{"created_at",now_utc()}};activate_domain(key+"-d"+dkey+".cloudiff.duckdns.org","version","P",cert);return cert;};
        auto alias=[&](long long num,long long dep,const std::string& name){if(!valid_label(name)||std::all_of(name.begin(),name.end(),[](unsigned char c){return std::isdigit(c);}))throw ValidationError("invalid_alias");if(state_["tenants"].contains(name))throw ValidationError("alias_in_use");auto& aliases=state_["aliases"];if(aliases.contains(name)&&aliases[name].value("public_number",0LL)!=num)throw ValidationError("alias_in_use");auto& item=aliases[name];if(!item.is_object())item=nlohmann::json::object();std::string cert=item.value("cert","");if(cert.empty())cert=ensure_certificate("cloudif-alias-"+name,{name+".cloudiff.duckdns.org"});const auto dkey=std::to_string(dep);std::string vcert;if(item.contains("versions")&&item["versions"].contains(dkey))vcert=item["versions"][dkey].value("cert","");if(vcert.empty())vcert=ensure_certificate("cloudif-alias-"+name+"-d"+dkey,{dkey+"."+name+".cloudiff.duckdns.org"});item["public_number"]=num;item["active_deploy"]=dep;item["cert"]=cert;item["versions"][dkey]={{"cert",vcert}};item["updated_at"]=now_utc();activate_domain(name+".cloudiff.duckdns.org","alias_stable","alias",cert);activate_domain(dkey+"."+name+".cloudiff.duckdns.org","alias_version","alias",vcert);return nlohmann::json{{"ok",true},{"alias",name},{"stable_url","https://"+name+".cloudiff.duckdns.org/"},{"version_url","https://"+dkey+"."+name+".cloudiff.duckdns.org/"}};};
        nlohmann::json result;
        if(path=="/domains/list"){
            if(!state_.contains("domains")||!state_["domains"].is_object())state_["domains"]=nlohmann::json::object();
            result={{"ok",true},{"count",state_["domains"].size()},{"domains",state_["domains"]}};
            return {200,std::move(result)};
        }
        if(path=="/domains/plan"){
            auto temp=state_;sync_domains_locked(temp);
            std::set<std::string> plan_removed;nlohmann::json plan_audit=nlohmann::json::object();
            apply_intent(temp,payload,plan_removed,plan_audit);
            const auto new_block=render_managed_block(temp);
            std::string old_block;
            if(!options_.dry_run){
                std::ifstream in(options_.nginx_conf_path);if(!in)throw std::runtime_error("nginx_live_open_failed");
                const std::string text((std::istreambuf_iterator<char>(in)),{});
                const std::string begin="# CloudIF managed publications BEGIN",end="# CloudIF managed publications END";
                const auto b=text.find(begin);const auto e=b==std::string::npos?std::string::npos:text.find(end,b);
                if(b!=std::string::npos&&e!=std::string::npos){std::size_t after=e+end.size();if(after<text.size()&&text[after]=='\n')after++;old_block=text.substr(b,after-b);}
            }
            const auto old_names=managed_server_names(old_block);
            const auto new_names=managed_server_names(new_block);
            const auto& domains=temp.contains("domains")&&temp["domains"].is_object()?temp["domains"]:nlohmann::json::object();
            std::string dropped;
            for(const auto& name:old_names){
                if(new_names.count(name)==0&&plan_removed.count(name)==0){
                    const bool explicitly_disabled=domains.contains(name)&&domains[name].is_object()&&domains[name].contains("enabled")&&domains[name]["enabled"].is_boolean()&&!domains[name]["enabled"].get<bool>();
                    if(!explicitly_disabled){if(!dropped.empty())dropped+=",";dropped+=name;}
                }
            }
            if(!dropped.empty())throw ValidationError("render_would_drop_vhosts:"+dropped);
            nlohmann::json added=nlohmann::json::array(),removed=nlohmann::json::array(),disabled=nlohmann::json::array();
            for(const auto& n:new_names)if(!old_names.count(n))added.push_back(n);
            for(const auto& n:old_names)if(!new_names.count(n))removed.push_back(n);
            for(auto it=domains.begin();it!=domains.end();++it)if(it.value().is_object()&&it.value().contains("enabled")&&it.value()["enabled"].is_boolean()&&!it.value()["enabled"].get<bool>())disabled.push_back(it.key());
            result={{"ok",true},{"would_change",!(old_block==new_block)},{"hosts_before",old_names.size()},{"hosts_after",new_names.size()},{"added",added},{"removed",removed},{"disabled",disabled},{"touched",plan_audit.value("touched",nlohmann::json::array())}};
            return {200,std::move(result)};
        }
        if(path=="/domains/reconcile"){
            sync_domains_locked(state_);
            apply_intent(state_,payload,allowed_removed_hosts,audit);
            is_reconcile=true;
            result={{"ok",true},{"reconciled",true},{"touched",audit.value("touched",nlohmann::json::array())}};
        }else if(path=="/version"){
            const auto num=as_int(payload.at("public_number"),"number"),dep=as_int(payload.at("deploy_number"),"number");version(num,dep);result={{"ok",true},{"public_number",num},{"deploy_number",dep},{"version_url","https://"+std::to_string(num)+"-d"+std::to_string(dep)+".cloudiff.duckdns.org/"}};
        }else if(path=="/stage"){
            const auto num=as_int(payload.at("public_number"),"number"),number=as_int(payload.at("number"),"number");validate_num(num,999999999,"stage");validate_num(number,999999,"stage");const std::string stage=payload.value("stage","");char letter=0;if(stage=="preview")letter='w';else if(stage=="homologation")letter='h';else if(stage=="publication")letter='p';else throw ValidationError("invalid_stage");const std::string name=std::to_string(num)+"-"+letter+std::to_string(number)+"-"+stage;auto& item=state_["stages"][name];std::string cert=item.is_object()?item.value("cert",""):"";if(cert.empty())cert=ensure_certificate("cloudif-stage-"+name,{name+".cloudiff.duckdns.org"});item={{"public_number",num},{"stage",stage},{"number",number},{"cert",cert},{"updated_at",now_utc()}};std::string code(1,static_cast<char>(std::toupper(letter)));code+=std::to_string(number);activate_domain(name+".cloudiff.duckdns.org","stage",code,cert);result={{"ok",true},{"public_number",num},{"stage",stage},{"number",number},{"stage_code",code},{"hostname",name+".cloudiff.duckdns.org"},{"url","https://"+name+".cloudiff.duckdns.org/"}};
        }else if(path=="/stage/delete"){
            const auto num=as_int(payload.at("public_number"),"number"),number=as_int(payload.at("number"),"number");validate_num(num,999999999,"stage");validate_num(number,999999,"stage");const std::string stage=payload.value("stage","");char letter=0;if(stage=="preview")letter='w';else if(stage=="homologation")letter='h';else if(stage=="publication")letter='p';else throw ValidationError("invalid_stage");const std::string name=std::to_string(num)+"-"+letter+std::to_string(number)+"-"+stage;const std::string host=name+".cloudiff.duckdns.org";std::string cert;if(state_["stages"].contains(name)&&state_["stages"][name].is_object())cert=state_["stages"][name].value("cert","");auto& d=state_["domains"][host];if(!d.is_object())d=nlohmann::json::object();d["enabled"]=false;d["template"]="stage";d["role"]=std::string(1,static_cast<char>(std::toupper(letter)));if(!cert.empty()&&!d.contains("cert"))d["cert"]=cert;d["disabled_at"]=now_utc();d["disabled_reason"]=payload.value("reason","stage_delete_disabled");d["updated_at"]=now_utc();result={{"ok",true},{"public_number",num},{"stage",stage},{"number",number},{"hostname",host},{"removed",false},{"disabled",true},{"certificate_preserved",cert}};
        }else if(path=="/alias"){
            const auto num=as_int(payload.at("public_number"),"number"),dep=as_int(payload.at("deploy_number"),"number");validate_num(num,999999999,"number");validate_num(dep,999999,"number");result=alias(num,dep,payload.value("alias",""));
        }else if(path=="/publish"){
            const auto num=as_int(payload.at("public_number"),"number"),dep=as_int(payload.at("deploy_number"),"number");validate_num(num,999999999,"number");validate_num(dep,999999,"number");const auto vcert=version(num,dep);auto& p=state_["projects"][std::to_string(num)];std::string scert=p.value("stable_cert","");if(scert.empty())scert=ensure_certificate("cloudif-p"+std::to_string(num),{std::to_string(num)+".cloudiff.duckdns.org"});p["stable_cert"]=scert;p["active_deploy"]=dep;p["versions"][std::to_string(dep)]["cert"]=vcert;activate_domain(std::to_string(num)+".cloudiff.duckdns.org","project","P",scert);const auto alias_name=payload.value("alias","");if(!alias_name.empty())(void)alias(num,dep,alias_name);result={{"ok",true},{"public_number",num},{"deploy_number",dep},{"stable_url","https://"+std::to_string(num)+".cloudiff.duckdns.org/"},{"version_url","https://"+std::to_string(num)+"-d"+std::to_string(dep)+".cloudiff.duckdns.org/"}};
        }else if(path=="/unpublish"){
            const auto num=as_int(payload.at("public_number"),"number");auto key=std::to_string(num);
            allowed_removed_hosts.insert(key+".cloudiff.duckdns.org");
            if(before.contains("projects")&&before["projects"].contains(key)){
                const auto& bp=before["projects"][key];
                if(bp.contains("versions")&&bp["versions"].is_object())for(auto vit=bp["versions"].begin();vit!=bp["versions"].end();++vit)allowed_removed_hosts.insert(key+"-d"+vit.key()+".cloudiff.duckdns.org");
            }
            if(before.contains("aliases")&&before["aliases"].is_object()){
                for(auto ait=before["aliases"].begin();ait!=before["aliases"].end();++ait){
                    if(ait.value().value("public_number",0LL)==num){
                        allowed_removed_hosts.insert(ait.key()+".cloudiff.duckdns.org");
                        if(ait.value().contains("versions")&&ait.value()["versions"].is_object())for(auto avit=ait.value()["versions"].begin();avit!=ait.value()["versions"].end();++avit)allowed_removed_hosts.insert(avit.key()+"."+ait.key()+".cloudiff.duckdns.org");
                    }
                }
            }
            const bool removed=state_["projects"].erase(key)>0;nlohmann::json removed_aliases=nlohmann::json::array();std::vector<std::string> doomed;for(auto it=state_["aliases"].begin();it!=state_["aliases"].end();++it)if(it.value().value("public_number",0LL)==num)doomed.push_back(it.key());for(const auto& name:doomed){state_["aliases"].erase(name);removed_aliases.push_back(name);}for(const auto& host:allowed_removed_hosts)state_["domains"].erase(host);result={{"ok",true},{"public_number",num},{"removed",removed},{"removed_aliases",removed_aliases}};
        }else if(path=="/tenant"){
            const std::string tenant=payload.value("tenant","");if(!valid_label(tenant))throw ValidationError("invalid_tenant");auto& item=state_["tenants"][tenant];std::string cert=item.is_object()?item.value("cert",""):"";if(cert.empty())cert=ensure_certificate("cloudif-tenant-"+tenant,{tenant+".cloudiff.duckdns.org"});item={{"cert",cert},{"updated_at",now_utc()}};activate_domain(tenant+".cloudiff.duckdns.org","tenant","tenant",cert);result={{"ok",true},{"tenant",tenant},{"hostname",tenant+".cloudiff.duckdns.org"},{"url","https://"+tenant+".cloudiff.duckdns.org/"},{"certificate",cert}};
        }else if(path=="/tenant/delete"){
            const std::string tenant=payload.value("tenant","");if(!valid_label(tenant))throw ValidationError("invalid_tenant");allowed_removed_hosts.insert(tenant+".cloudiff.duckdns.org");std::string cert;if(state_["tenants"].contains(tenant))cert=state_["tenants"][tenant].value("cert","");const bool removed=state_["tenants"].erase(tenant)>0;state_["domains"].erase(tenant+".cloudiff.duckdns.org");result={{"ok",true},{"tenant",tenant},{"removed",removed},{"certificate_preserved",cert}};
        }else return {404,{{"ok",false},{"error","not_found"}}};
        sync_domains_locked(state_);
        const auto outcome=render_locked(allowed_removed_hosts);
        save_state_locked();
        if(is_reconcile){
            result["changed"]=outcome.changed;
            result["hosts"]=outcome.hosts;
            result["backup"]=outcome.backup;
            result["intent_count"]=state_["domains"].size();
        }
        return {200,std::move(result)};
    }catch(const ValidationError& e){state_=before;return {422,{{"ok",false},{"error","ValueError"},{"detail",error_detail(e)}}};}
    catch(const std::exception& e){state_=before;return {422,{{"ok",false},{"error","RuntimeError"},{"detail",error_detail(e)}}};}
}
PublisherOptions publisher_options_from_environment(){PublisherOptions o;o.bind_address=env_or("CLOUDIFF_PUBLISHER_BIND","127.0.0.1");o.port=static_cast<unsigned short>(std::clamp(env_int("CLOUDIFF_PUBLISHER_PORT",18260),1,65535));o.token=env_or("CLOUDIFF_PUBLISHER_TOKEN");o.state_path=env_or("CLOUDIFF_PUBLISHER_STATE","/var/lib/cloudiff-v2/publisher-shadow/state.json");o.nginx_conf_path=env_or("CLOUDIFF_PUBLISHER_NGINX_CONF","/var/lib/cloudiff-v2/publisher-shadow/http.conf");o.dry_run=env_bool("CLOUDIFF_PUBLISHER_DRY_RUN",true);o.acme_enabled=env_bool("CLOUDIFF_PUBLISHER_ACME_ENABLED",false);o.certificate_root=env_or("CLOUDIFF_PUBLISHER_CERT_ROOT","/srv/cloudif/proxy/npm/letsencrypt/live");return o;}
int run_npm_publisher_server(const PublisherOptions& options){
    NpmPublisherProvider provider(options);asio::io_context io;tcp::acceptor acceptor(io,{asio::ip::make_address(options.bind_address),options.port});acceptor.set_option(asio::socket_base::reuse_address(true));
    for(;;){tcp::socket socket(io);acceptor.accept(socket);std::thread([&provider,s=std::move(socket)]() mutable {try{beast::flat_buffer buffer;http::request_parser<http::string_body> parser;parser.body_limit(1024*1024);http::read(s,buffer,parser);auto req=parser.release();std::string target(req.target());if(auto q=target.find('?');q!=std::string::npos)target.resize(q);const auto token_view=req["X-CloudIF-Token"];const std::string token(token_view.data(),token_view.size());auto r=provider.handle(req.method_string(),target,token,req.body());http::response<http::string_body> res{static_cast<http::status>(r.status),req.version()};res.set(http::field::content_type,"application/json");res.keep_alive(false);res.body()=r.body.dump();res.prepare_payload();http::write(s,res);beast::error_code ec;s.shutdown(tcp::socket::shutdown_send,ec);}catch(const std::exception&){}}).detach();}
}
}
